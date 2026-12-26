//go:build js && wasm

// Command demo runs the dashboard inside a browser tab; web/demo.js calls it for every navigation.
package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"syscall/js"

	"ledgergate/internal/demo"
)

// handle takes method, path, form body and saved state, and returns the page, its path and the new state.
func handle(_ js.Value, args []js.Value) any {
	state := demo.Load(args[3].String())
	handler := state.Handler()
	method, path, body := args[0].String(), args[1].String(), args[2].String()
	for range 5 {
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		if location := w.Header().Get("Location"); location != "" {
			method, path, body = http.MethodGet, location, ""
			continue
		}
		return map[string]any{"html": w.Body.String(), "path": path, "state": state.Save()}
	}
	panic("redirect loop")
}

func main() {
	js.Global().Set("ledgerGate", js.FuncOf(handle))
	select {}
}
