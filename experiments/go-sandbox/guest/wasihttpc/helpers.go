package wasihttpc

// Copied from go.bytecodealliance.org/wasi@v0.1.2 wasihttp/adapter_p2.go (client helpers only).

import (
	"fmt"
	"net/http"

	types "go.bytecodealliance.org/wasi/imports/wasi_http_0_2_8_types"
	"wit_component/wasihttpc/httpconv"
)

func wasiToHTTPHeader(src *types.Fields, dest *http.Header) {
	httpconv.AddEntries(*dest, src.Entries())
}

func httpToWASIHeader(src http.Header, dest *types.Fields) error {
	for k, v := range src {
		res := dest.Set(k, httpconv.FieldValues(v))
		if res.IsErr() {
			return fmt.Errorf("failed to set header %s: %v", k, res.Err())
		}
	}
	return nil
}

func toWASIMethod(s string) types.Method {
	switch s {
	case http.MethodConnect:
		return types.MakeMethodConnect()
	case http.MethodDelete:
		return types.MakeMethodDelete()
	case http.MethodGet:
		return types.MakeMethodGet()
	case http.MethodHead:
		return types.MakeMethodHead()
	case http.MethodOptions:
		return types.MakeMethodOptions()
	case http.MethodPatch:
		return types.MakeMethodPatch()
	case http.MethodPost:
		return types.MakeMethodPost()
	case http.MethodPut:
		return types.MakeMethodPut()
	case http.MethodTrace:
		return types.MakeMethodTrace()
	default:
		return types.MakeMethodOther(s)
	}
}
