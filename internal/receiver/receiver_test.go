package receiver

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"ledgergate/internal/webhook"
)

func TestReceiverVerifiesAndDeduplicates(t *testing.T) {
	srv := httptest.NewServer((&Receiver{Secret: "s"}).Handler())
	defer srv.Close()
	send := func(body, secret string) int {
		req, _ := http.NewRequest("POST", srv.URL+"/webhooks", strings.NewReader(body))
		req.Header.Set(webhook.SignatureHeader, webhook.Sign([]byte(body), time.Now(), secret))
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	mode := func(failing, site string) int {
		req, _ := http.NewRequest("POST", srv.URL+"/mode", strings.NewReader("failing="+failing))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("Sec-Fetch-Site", site)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}

	const event = `{"id":"evt_1","type":"payment.created"}`
	for name, got := range map[string][2]int{
		"bad signature": {send(event, "other"), 401},
		"bad body":      {send("{", "s"), 400},
		"accepted":      {send(event, "s"), 200},
		"too large":     {send(strings.Repeat("x", 65<<10), "s"), 413},
		"cross-site":    {mode("true", "cross-site"), 403},
	} {
		if got[0] != got[1] {
			t.Errorf("%s: %d, want %d", name, got[0], got[1])
		}
	}
	if got := send(event, "s"); got != 200 {
		t.Errorf("duplicate: %d", got)
	}
	mode("true", "same-origin")
	if got := send(event, "s"); got != 503 {
		t.Errorf("outage: %d", got)
	}
	resp, err := http.Get(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	page, _ := io.ReadAll(resp.Body)
	if !strings.Contains(string(page), "duplicate, ignored") {
		t.Error("duplicate not reported")
	}
}
