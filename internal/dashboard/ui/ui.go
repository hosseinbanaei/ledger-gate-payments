// Package ui holds the dashboard's templates and styles, shared by the server and the browser demo.
package ui

import (
	"bytes"
	"embed"
	"encoding/json"
	"html/template"
	"io/fs"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"ledgergate/internal/ledger"
	"ledgergate/internal/money"
	"ledgergate/internal/payment"
)

//go:embed templates static
var files embed.FS

var pages = template.Must(template.New("").Funcs(template.FuncMap{
	"money": money.Format,
	"when":  func(t time.Time) string { return t.UTC().Format("02 Jan 15:04:05") },
	"words": func(s string) string { return strings.ReplaceAll(s, "_", " ") },
	"json": func(v json.RawMessage) string {
		var out bytes.Buffer
		if json.Indent(&out, v, "", "  ") != nil {
			return string(v)
		}
		return out.String()
	},
}).ParseFS(files, "templates/*.html"))

// Static is the stylesheet directory.
func Static() fs.FS {
	static, _ := fs.Sub(files, "static")
	return static
}

type View struct {
	Title, Page, Merchant, Message string
	// DemoKey is set only by the browser demo, which has no server behind it.
	DemoKey string
	Data    any
}

type Overview struct {
	Balances []ledger.Balance
	Payments []payment.Payment
	Counts   map[string]int
	Worker   bool
}

func Render(w http.ResponseWriter, status int, name string, v View) {
	var out bytes.Buffer
	if err := pages.ExecuteTemplate(&out, name, v); err != nil {
		slog.Error("render", "page", name, "error", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	_, _ = w.Write(out.Bytes())
}
