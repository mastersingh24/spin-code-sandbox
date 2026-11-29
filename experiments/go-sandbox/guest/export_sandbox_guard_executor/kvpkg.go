package export_sandbox_guard_executor

// The "spin/kv" package that user code imports: declarations for the type
// checker, and a native table whose calls go to guard-io's scoped
// fermyon:spin/key-value (KV policy and namespacing stay in guard-io).

import (
	"errors"
	"fmt"
	"reflect"

	"github.com/traefik/yaegi/v2/vm"

	kv "wit_component/fermyon_spin_key_value"
)

const kvAPI = `package kv

// Get returns the value of key, or "" and no error when it is absent.
func Get(key string) (string, error)

// Set stores value under key.
func Set(key, value string) error

// Delete removes key.
func Delete(key string) error

// Exists reports whether key is present.
func Exists(key string) (bool, error)

// Keys lists the keys of this sandbox.
func Keys() ([]string, error)
`

func kvErr(e kv.Error) error {
	switch e.Tag() {
	case kv.Error_AccessDenied:
		return errors.New("kv: access denied (kvEnabled is false)")
	case kv.Error_NoSuchStore:
		return errors.New("kv: no such store")
	case kv.Error_StoreTableFull:
		return errors.New("kv: store table full")
	default:
		return fmt.Errorf("kv: %s", e.Other())
	}
}

// runStore is the store of the current run, opened on first use and dropped
// by closeRunStore at the end of Run (one open per request, not per call).
var runStore *kv.Store

func closeRunStore() {
	if runStore != nil {
		runStore.Drop()
		runStore = nil
	}
}

func withStore[T any](f func(*kv.Store) (T, error)) (T, error) {
	var zero T
	if runEnded {
		return zero, errRunEnded
	}
	if runStore == nil {
		r := kv.StoreOpen("default")
		if r.IsErr() {
			return zero, kvErr(r.Err())
		}
		runStore = r.Ok()
	}
	return f(runStore)
}

func kvGet(key string) (string, error) {
	return withStore(func(st *kv.Store) (string, error) {
		g := st.Get(key)
		if g.IsErr() {
			return "", kvErr(g.Err())
		}
		if g.Ok().IsNone() {
			return "", nil
		}
		return string(g.Ok().Some()), nil
	})
}

func kvSet(key, value string) error {
	_, err := withStore(func(st *kv.Store) (struct{}, error) {
		if r := st.Set(key, []byte(value)); r.IsErr() {
			return struct{}{}, kvErr(r.Err())
		}
		return struct{}{}, nil
	})
	return err
}

func kvDelete(key string) error {
	_, err := withStore(func(st *kv.Store) (struct{}, error) {
		if r := st.Delete(key); r.IsErr() {
			return struct{}{}, kvErr(r.Err())
		}
		return struct{}{}, nil
	})
	return err
}

func kvExists(key string) (bool, error) {
	return withStore(func(st *kv.Store) (bool, error) {
		r := st.Exists(key)
		if r.IsErr() {
			return false, kvErr(r.Err())
		}
		return r.Ok(), nil
	})
}

func kvKeys() ([]string, error) {
	return withStore(func(st *kv.Store) ([]string, error) {
		r := st.GetKeys()
		if r.IsErr() {
			return nil, kvErr(r.Err())
		}
		return r.Ok(), nil
	})
}

func init() {
	vm.RegisterNativePackage(&vm.Package{Path: "spin/kv", Funcs: map[string]reflect.Value{
		"Get":    reflect.ValueOf(kvGet),
		"Set":    reflect.ValueOf(kvSet),
		"Delete": reflect.ValueOf(kvDelete),
		"Exists": reflect.ValueOf(kvExists),
		"Keys":   reflect.ValueOf(kvKeys),
	}})
	vm.RegisterHostPackageSource("spin/kv", kvAPI)
}
