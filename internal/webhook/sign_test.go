package webhook

import (
	"testing"
	"time"
)

func TestVerify(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	body := []byte(`{"id":"evt_1"}`)
	header := Sign(body, now, "new", "old")

	for _, secret := range []string{"new", "old"} {
		if err := Verify(header, body, secret, now); err != nil {
			t.Errorf("secret %q rejected: %v", secret, err)
		}
	}
	for name, err := range map[string]error{
		"wrong secret":  Verify(header, body, "other", now),
		"tampered body": Verify(header, []byte(`{"id":"evt_2"}`), "new", now),
		"too old":       Verify(header, body, "new", now.Add(Tolerance+time.Second)),
		"from future":   Verify(header, body, "new", now.Add(-Tolerance-time.Second)),
		"empty header":  Verify("", body, "new", now),
	} {
		if err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestBlockedAddress(t *testing.T) {
	for addr, blocked := range map[string]bool{
		"127.0.0.1": true, "10.1.2.3": true, "169.254.169.254": true, "::1": true,
		"192.168.1.1": true, "100.64.0.1": true, "0.0.0.0": true, "::ffff:127.0.0.1": true,
		"93.184.216.34": false, "2606:4700::1111": false,
		"0.1.2.3": true, "192.0.0.8": true, "198.18.0.1": true, "240.0.0.1": true,
		"64:ff9b::a9fe:a9fe": true, "64:ff9b:1::1": true, "2002:7f00:1::": true,
	} {
		if got := blockedAddress(addr); got != blocked {
			t.Errorf("blockedAddress(%s) = %v", addr, got)
		}
	}
}

func TestBackoff(t *testing.T) {
	for attempt := 1; attempt <= 30; attempt++ {
		d := Backoff(time.Second, attempt)
		if d <= 0 || d > maxBackoff*3/2 {
			t.Fatalf("attempt %d: %s", attempt, d)
		}
	}
	if Backoff(time.Second, 4) < 8*time.Second {
		t.Error("backoff is not exponential")
	}
}
