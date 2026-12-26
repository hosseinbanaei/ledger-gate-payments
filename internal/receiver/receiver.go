// Package receiver is a local webhook endpoint for trying out signatures, retries and
// idempotent processing.
package receiver

import (
	"encoding/json"
	"html/template"
	"io"
	"net/http"
	"slices"
	"sync"
	"time"

	"ledgergate/internal/webhook"
)

const keep = 100

type message struct {
	At            time.Time
	EventID, Type string
	Result        string
}

type Receiver struct {
	Secret string

	mu       sync.Mutex
	failing  bool
	seen     map[string]bool
	messages []message
}

var page = template.Must(template.New("").Parse(`<!doctype html><html lang="en"><meta charset="utf-8">
<title>LedgerGate webhook receiver</title><h1>Webhook receiver</h1>
<p>Mode: <strong>{{if .Failing}}rejecting every delivery with 503{{else}}accepting{{end}}</strong></p>
<form method="post" action="/mode"><button name="failing" value="{{not .Failing}}">{{if .Failing}}Accept deliveries{{else}}Simulate an outage{{end}}</button></form>
<p><a href="/">Refresh</a></p>
<table border="1" cellpadding="4"><tr><th>Time (UTC)</th><th>Type</th><th>Event</th><th>Result</th></tr>
{{range .Messages}}<tr><td>{{.At.Format "15:04:05"}}</td><td>{{.Type}}</td><td>{{.EventID}}</td><td>{{.Result}}</td></tr>{{end}}</table>`))

func (rc *Receiver) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /webhooks", rc.receive)
	mux.Handle("POST /mode", http.NewCrossOriginProtection().Handler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rc.mu.Lock()
		rc.failing = r.FormValue("failing") == "true"
		rc.mu.Unlock()
		http.Redirect(w, r, "/", http.StatusSeeOther)
	})))
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, _ *http.Request) {
		rc.mu.Lock()
		data := struct {
			Failing  bool
			Messages []message
		}{rc.failing, slices.Clone(rc.messages)}
		rc.mu.Unlock()
		slices.Reverse(data.Messages)
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_ = page.Execute(w, data)
	})
	return mux
}

func (rc *Receiver) receive(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 64<<10))
	if err != nil {
		w.WriteHeader(http.StatusRequestEntityTooLarge)
		return
	}
	var event webhook.Event
	status, result := http.StatusOK, "processed"
	rc.mu.Lock()
	defer rc.mu.Unlock()
	switch {
	case webhook.Verify(r.Header.Get(webhook.SignatureHeader), body, rc.Secret, time.Now()) != nil:
		status, result = http.StatusUnauthorized, "rejected: bad signature"
	case json.Unmarshal(body, &event) != nil:
		status, result = http.StatusBadRequest, "rejected: bad body"
	case rc.failing:
		status, result = http.StatusServiceUnavailable, "rejected: simulated outage"
	case rc.seen[event.ID]:
		result = "duplicate, ignored"
	default:
		// shortcut: in-memory deduplication; a real consumer stores event IDs with its data.
		if rc.seen == nil || len(rc.seen) > 10000 {
			rc.seen = map[string]bool{}
		}
		rc.seen[event.ID] = true
	}
	rc.messages = append(rc.messages, message{time.Now().UTC(), event.ID, event.Type, result})
	if len(rc.messages) > keep {
		rc.messages = rc.messages[1:]
	}
	w.WriteHeader(status)
}
