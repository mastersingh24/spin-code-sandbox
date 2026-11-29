package export_sandbox_guard_executor

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"runtime"
	"runtime/debug"
	"strings"
	"time"
	_ "unsafe"

	. "wit_component/sandbox_guard_executor"

	"github.com/traefik/yaegi/v2/host"
	"github.com/traefik/yaegi/v2/stdtypes"
	"github.com/traefik/yaegi/v2/vm"

	_ "github.com/traefik/yaegi/v2/aot/all"

	witTypes "go.bytecodealliance.org/pkg/wit/types"

	kv "wit_component/fermyon_spin_key_value"
)

// Outbound HTTP of user code (http.Get, http.DefaultClient) goes through
// wasi:http/outgoing-handler, which guard-io filters. yaegi gives each machine
// its own DefaultTransport, starting as the host's when it is not an
// *http.Transport.
func init() {
	// wasi:http, except loopback hosts: Go's in-process network (transport.go).
	http.DefaultTransport = defaultTransport
	// Decoded once here so that a Wizer snapshot of _initialize contains it.
	_, _ = stdtypes.Load()
	// Do not let a snapshot carry the build-time argv.
	os.Args = []string{"main"}
}

// wizerInit is the Wizer init function: the Go runtime and package inits
// (including stdtypes.Load) have already run in _initialize.
//
//go:wasmexport wizer_init
func wizerInit() {
	s, err := newSession()
	if err != nil {
		panic(err) // fails the build: for example stale AOT copies
	}
	templateSession = s
	// Free the garbage of the build so that the snapshot holds live data only.
	runtime.GC()
}

//go:linkname useGCAllocations go.bytecodealliance.org/pkg/wit/runtime.useGCAllocations
var useGCAllocations bool

// wizerResume replaces _initialize in the snapshot. The adapter's own state
// is not in the snapshot: let it set itself up (its first call allocates
// through cabi_realloc) while cabi_realloc still takes the import-free path,
// as during a normal _initialize.
//
//go:wasmexport wizer_resume
func wizerResume() {
	useGCAllocations = false
	_ = time.Now()
	useGCAllocations = true
	reseedRuntime()
}

// kvProbe does a native set/get through guard-io's scoped key-value store.
func kvProbe() string {
	r := kv.StoreOpen("default")
	if r.IsErr() {
		return fmt.Sprintf("kv open: denied (error tag %d)", r.Err().Tag())
	}
	st := r.Ok()
	defer st.Drop()
	if s := st.Set("probe", []byte("v1")); s.IsErr() {
		return fmt.Sprintf("kv set: error tag %d", s.Err().Tag())
	}
	g := st.Get("probe")
	if g.IsErr() {
		return fmt.Sprintf("kv get: error tag %d", g.Err().Tag())
	}
	if g.Ok().IsNone() {
		return "kv get: none"
	}
	return "kv get: " + string(g.Ok().Some())
}

// BodyStream yields a buffered body in chunks.
type BodyStream struct {
	handle int32
	pinner runtime.Pinner
	data   []byte
	done   bool
}

func (s *BodyStream) Read() BodyChunk {
	if s.done || len(s.data) == 0 {
		s.done = true
		return MakeBodyChunkDone()
	}
	n := min(len(s.data), 16<<10)
	c := s.data[:n]
	s.data = s.data[n:]
	return MakeBodyChunkChunk(c)
}

func (s *BodyStream) OnDrop() {}

// timing goes to stderr of the guest when SPIKE_TIMING is in the code.
var timing bool

func tlog(format string, a ...any) {
	if timing {
		fmt.Fprintf(os.Stderr, "[timing] "+format+"\n", a...)
	}
}

func decls(code string) (hasMain, hasHandle bool, err error) {
	f, err := parser.ParseFile(token.NewFileSet(), "main.go", code, parser.SkipObjectResolution)
	if err != nil {
		return false, false, err
	}
	for _, d := range f.Decls {
		if fd, ok := d.(*ast.FuncDecl); ok && fd.Recv == nil {
			switch fd.Name.Name {
			case "main":
				hasMain = true
			case "Handle":
				hasHandle = true
			}
		}
	}
	return
}

func errText(err error) string {
	var pe *vm.PanicError
	if errors.As(err, &pe) {
		s := pe.Error()
		if pe.Trace != "" {
			s += "\n" + pe.Trace
		}
		return s
	}
	return err.Error()
}

func isLoadErr(err error) bool {
	var le *vm.LoadError
	var ce *vm.CompileError
	var pf *vm.PreflightError
	// Load-time refusals of the restricted stdlib (unsafe, syscall, ...) are
	// client errors too.
	return errors.As(err, &le) || errors.As(err, &ce) || errors.As(err, &pf) ||
		strings.Contains(err.Error(), "is restricted: ")
}

func buildRequest(in witTypes.Option[RunInput]) (*http.Request, error) {
	method, path := "GET", "/"
	var hdrs, query []witTypes.Tuple2[string, string]
	var body []byte
	if in.IsSome() {
		i := in.Some()
		if i.Method != "" {
			method = i.Method
		}
		if i.Path != "" {
			path = i.Path
		}
		hdrs, query = i.Headers, i.Query
		if i.Body.IsSome() {
			body = i.Body.Some()
		}
	}
	u, err := url.Parse("http://go-sandbox.localhost" + path)
	if err != nil {
		return nil, err
	}
	q := u.Query()
	for _, kv := range query {
		q.Add(kv.F0, kv.F1)
	}
	u.RawQuery = q.Encode()
	r := httptest.NewRequest(method, u.String(), bytes.NewReader(body))
	for _, kv := range hdrs {
		r.Header.Add(kv.F0, kv.F1)
	}
	return r, nil
}

// wallLimit bounds one evaluation in wall-clock time.
const wallLimit = 10 * time.Second

// eval runs s.Eval under guarded. final: this evaluation ends the run when
// it returns (main(), or a file without main and Handle).
func eval(s *vm.Session, src string, final bool) (res []*vm.Object, err error) {
	ctx, cancel := context.WithTimeout(context.Background(), wallLimit)
	defer cancel()
	curCancel = cancel
	err = guarded(func() error {
		var e error
		res, e = s.Eval(ctx, src)
		return e
	}, final)
	if err != nil {
		return nil, err
	}
	return res, nil
}

// guarded runs f, which runs user code, on its own goroutine while this (the
// export's) goroutine waits for it, for an os.Exit of the program (userExit),
// or on a timer: with a timer pending, the Go runtime never sees "all
// goroutines are asleep" (a fatal error that traps the whole composed
// instance). It returns f's error, an *exitError, or a wall-clock error.
// The run ends (endRun) when f fails, or returns with final, on f's
// goroutine before this one wakes; when the program exits; or on the timer.
func guarded(f func() error, final bool) error {
	done := make(chan error, 1)
	exitArmed = true
	defer func() { exitArmed = false }()
	go func() {
		var err error
		defer func() {
			if r := recover(); r != nil {
				err = fmt.Errorf("internal error: %v", r)
			}
			if err != nil || final {
				endRun()
			}
			done <- err
		}()
		err = f()
	}()
	t := time.NewTimer(wallLimit + time.Second)
	defer t.Stop()
	select {
	case err := <-done:
		return err
	case code := <-exitCh:
		return &exitError{code}
	case <-t.C:
		endRun()
		return fmt.Errorf("wall-clock limit exceeded (%v): the program blocked (deadlock?)", wallLimit)
	}
}

// The end of a run. Go discards the goroutines still running when main
// returns or the program exits (design 3.5); here they are goroutines of
// this instance, which only stop when the instance is dropped, and they run
// whenever the export's goroutine yields (a GC can preempt it). endRun, on
// the goroutine that ends the run and before any other can run, makes their
// work invisible:
//   - the outcome is decided: the goroutine-panic record is frozen
//     (runPanic) and later panics are ignored;
//   - stdout and stderr are closed, so later output is not captured;
//   - KV and outbound HTTP refuse (runEnded);
//   - the machine is closed (vm.Machine.Close, synchronous): every
//     interpreted goroutine, also one whose call already returned, stops
//     with ErrClosed at its next refill of steps (at most 64Ki steps) or at
//     once in a wait, and a go statement or a callback no longer runs.
//     Cancelling the context is not enough: yaegi applies it from a
//     context.AfterFunc goroutine, which a busy goroutine scheduled first
//     outruns, and not at all to the goroutines of a call that returned;
//   - the context of the evaluation is cancelled (a Handle's r.Context() is
//     done, as in net/http once the handler returns).
var (
	runEnded   bool
	runPanic   any
	curCancel  context.CancelFunc
	curMachine *vm.Machine
)

var errRunEnded = errors.New("the program has ended (main returned or os.Exit)")

func endRun() {
	if runEnded {
		return
	}
	runEnded = true
	runPanic = goPanic
	_ = os.Stdout.Close()
	_ = os.Stderr.Close()
	if curMachine != nil {
		curMachine.Close()
	}
	if curCancel != nil {
		curCancel()
	}
}

// os.Exit, log.Fatal* and the Fatal methods of the loggers end the program as
// in Go: no deferred call runs, in any goroutine, and recover cannot stop
// them. yaegi's restricted stdlib would panic instead; with Options.Exit
// (fork patch P9) it calls userExit on the goroutine that ends the program.
// userExit ends the run (endRun), hands the code to guarded and parks its
// own goroutine forever, so it never unwinds. Run then returns: the
// instance is discarded with the parked goroutines.
var (
	// exitCh receives the code of the exit that ended the run.
	exitCh = make(chan int, 1)
	// exitArmed is true while guarded waits: an exit is then never on the
	// export's goroutine. Otherwise (user code reached from the glue)
	// userExit returns and yaegi panics as before, which the glue recovers
	// (or, after the end of the run, which is ignored), rather than parking
	// the only goroutine that can return.
	exitArmed bool
)

func userExit(code int) {
	if !exitArmed {
		return
	}
	if !runEnded {
		endRun()
		exitCh <- code
	}
	// After the end of the run, a late exit only stops its goroutine.
	select {}
}

// exitError is the error of a run that ended with os.Exit (or log.Fatal).
type exitError struct{ code int }

func (e *exitError) Error() string { return fmt.Sprintf("vm eval: os.Exit(%d)", e.code) }

// exitOutcome maps the end of a script by os.Exit: code 0 is a success, as
// in Go (unless a goroutine panicked before the exit), else an error with
// the code.
func exitOutcome(e *exitError) Outcome {
	if e.code != 0 {
		return MakeOutcomeMain(witTypes.Some(e.Error()))
	}
	if runPanic != nil {
		return MakeOutcomeMain(witTypes.Some(fmt.Sprintf("panic in goroutine: %v", runPanic)))
	}
	return MakeOutcomeMain(witTypes.None[string]())
}

// Run evaluates user Go source with a fresh yaegi v2 session.
func Run(code string, input witTypes.Option[RunInput]) (out Outcome) {
	defer closeRunStore()
	// The guest itself must never trap: any Go panic of the glue is an outcome.
	defer func() {
		if r := recover(); r != nil {
			out = MakeOutcomeMain(witTypes.Some(fmt.Sprintf("internal error: %v", r)))
		}
	}()
	timing = spike(code, "SPIKE_TIMING")
	if spike(code, "SPIKE_KV") {
		fmt.Println(kvProbe())
	}
	t0 := time.Now()
	if err := checkNesting(code); err != nil {
		return MakeOutcomeCompileError(err.Error())
	}
	hasMain, hasHandle, err := decls(code)
	if err != nil {
		return MakeOutcomeCompileError(err.Error())
	}
	goPanic, runPanic, runEnded, curCancel, curMachine = nil, nil, false, nil, nil
	exitCh = make(chan int, 1)
	if spike(code, "SPIKE_GCON") {
		debug.SetGCPercent(100)
	}
	var s *vm.Session
	spikeJSONNative = spike(code, "SPIKE_JSONNATIVE")
	if templateSession != nil && !spike(code, "SPIKE_FRESHSESSION") && !spikeJSONNative {
		// Built at pre-init; consumed so that no session ever serves two runs.
		s, templateSession = templateSession, nil
	} else {
		var err error
		if s, err = newSession(); err != nil {
			return MakeOutcomeMain(witTypes.Some("internal error: " + err.Error()))
		}
	}
	curMachine = s.Machine()
	tlog("session %v", time.Since(t0))
	var gc0 runtime.MemStats
	if timing {
		runtime.ReadMemStats(&gc0)
		defer func() {
			var gc1 runtime.MemStats
			runtime.ReadMemStats(&gc1)
			tlog("run total %v, GCs %d, heap %d MiB, sys %d MiB", time.Since(t0), gc1.NumGC-gc0.NumGC, gc1.HeapAlloc>>20, gc1.Sys>>20)
		}()
	}
	t1 := time.Now()
	if _, err := eval(s, code, !hasMain && !hasHandle); err != nil {
		var ee *exitError
		if errors.As(err, &ee) {
			return exitOutcome(ee)
		}
		if isLoadErr(err) {
			return MakeOutcomeCompileError(errText(err))
		}
		return MakeOutcomeMain(witTypes.Some(errText(err)))
	}
	tlog("eval decls %v", time.Since(t1))
	if hasHandle {
		res, err := eval(s, "Handle", false)
		if err != nil || len(res) != 1 {
			return MakeOutcomeCompileError(fmt.Sprintf("Handle: %v", err))
		}
		v, err := res[0].Interface()
		if err != nil {
			return MakeOutcomeCompileError(fmt.Sprintf("Handle: %v", err))
		}
		h, ok := v.(func(http.ResponseWriter, *http.Request))
		if !ok {
			return MakeOutcomeCompileError(fmt.Sprintf("Handle has type %T, want func(http.ResponseWriter, *http.Request)", v))
		}
		req, err := buildRequest(input)
		if err != nil {
			return MakeOutcomeCompileError("invalid input: " + err.Error())
		}
		rec := httptest.NewRecorder()
		// The response is copied on Handle's goroutine as soon as Handle
		// returns, before the run ends: later writes of its goroutines to the
		// ResponseWriter are not seen.
		var status int
		var hs []witTypes.Tuple2[string, string]
		var b []byte
		ctx, cancel := context.WithTimeout(req.Context(), wallLimit)
		defer cancel()
		curCancel = cancel
		req = req.WithContext(ctx)
		herr := guarded(func() (err error) {
			defer func() {
				if r := recover(); r != nil {
					err = fmt.Errorf("%v", r)
				}
			}()
			h(rec, req)
			resp := rec.Result()
			status = resp.StatusCode
			b, _ = io.ReadAll(resp.Body)
			for k, vs := range resp.Header {
				for _, v := range vs {
					hs = append(hs, witTypes.Tuple2[string, string]{F0: strings.ToLower(k), F1: v})
				}
			}
			return nil
		}, true)
		var ee *exitError
		if errors.As(herr, &ee) {
			// The process of a server ends: there is no response to send.
			return MakeOutcomeHandlerError(fmt.Sprintf("os.Exit(%d)", ee.code))
		}
		if herr == nil && runPanic != nil {
			herr = fmt.Errorf("panic: %v", runPanic)
		}
		if herr != nil {
			return MakeOutcomeHandlerError(herr.Error())
		}
		return MakeOutcomeHandlerResponse(HandlerResponse{Status: uint16(status), Headers: hs, Body: &BodyStream{data: b}})
	}
	if hasMain {
		t2 := time.Now()
		if _, err := eval(s, "main()", true); err != nil {
			var ee *exitError
			if errors.As(err, &ee) {
				return exitOutcome(ee)
			}
			return MakeOutcomeMain(witTypes.Some(errText(err)))
		}
		tlog("main %v", time.Since(t2))
	}
	if runPanic != nil {
		return MakeOutcomeMain(witTypes.Some(fmt.Sprintf("panic in goroutine: %v", runPanic)))
	}
	return MakeOutcomeMain(witTypes.None[string]())
}

// maxNest bounds nested interpreter runs through native callbacks (String via
// fmt, MarshalJSON via json, sort.Slice): about 1000 exhaust the wasm stack.
const maxNest = 100

// goPanic records the first panic of a plugin goroutine in the current run,
// as text: it is formatted on the panicking goroutine (a String or Error
// method of the value is user code), never on the export's goroutine.
var goPanic any

// templateSession is a session built with every request-independent option,
// at pre-init (wizer_init) when the component is snapshotted, else nil.
var templateSession *vm.Session

// newSession builds a session with only request-independent state: the
// restricted stdlib, AOT mode, limits, stdio files (fd 1 and 2, captured by
// guard-io per request) and the spin/kv host package. Request-specific state
// (deadlines, the GoPanic record, the KV store) is set per run.
func newSession() (*vm.Session, error) {
	opts := host.Options()
	opts.StaleAOTFallback = false
	opts.Stdout, opts.Stderr = os.Stdout, os.Stderr
	opts.Cancel = true
	opts.MaxMemory = maxMemory
	if opts.Modes == nil {
		opts.Modes = map[string]vm.Mode{}
	}
	opts.Modes["spin/kv"] = vm.ModeNative
	opts.Exit = userExit
	if spikeJSONNative {
		opts.Modes["encoding/json"] = vm.ModeNative
	}
	opts.GoPanic = func(r any) {
		if runEnded {
			return // after the end of the run: Go would never have run it
		}
		msg := fmt.Sprint(r)
		if runEnded {
			return // formatting it ended the run (an Error method that exits)
		}
		if goPanic == nil {
			goPanic = msg
		}
		fmt.Fprintln(os.Stderr, "panic in goroutine:", msg)
	}
	s, err := vm.NewSession(opts)
	if err != nil {
		return nil, err
	}
	// wasm call stack is far smaller than gc's 1 GB goroutine stack.
	s.Machine().MaxNest = maxNest
	return s, nil
}

// spikeJSONNative (spike only): run encoding/json natively instead of its AOT copy.
var spikeJSONNative bool
