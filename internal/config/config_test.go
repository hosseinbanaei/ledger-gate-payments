package config

import (
	"encoding/base64"
	"strings"
	"testing"
)

func setValid(t *testing.T) {
	t.Setenv("LG_DATABASE_URL", "postgres://localhost/lg")
	t.Setenv("LG_SECRET_KEY", base64.StdEncoding.EncodeToString(make([]byte, 32)))
}

func TestLoadDefaultsAreSafe(t *testing.T) {
	setValid(t)
	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if !c.CookieSecure || c.TrustProxy || c.AllowPrivateHooks || len(c.Chains) != 0 {
		t.Errorf("unsafe defaults: %+v", c)
	}
}

func TestLoadRefusesBadValues(t *testing.T) {
	for name, value := range map[string]string{
		"LG_DATABASE_URL":     "",
		"LG_SECRET_KEY":       "c2hvcnQ=",
		"LG_COOKIE_SECURE":    "yes please",
		"LG_FEE_BPS":          "10000",
		"LG_CONFIRMATIONS":    "0",
		"LG_PENDING_DELAY":    "-1s",
		"LG_ANVIL_RPC_URL":    "http://localhost:8545", // without its contract
		"LG_SEPOLIA_CONTRACT": "0x1",
	} {
		t.Run(name, func(t *testing.T) {
			setValid(t)
			t.Setenv(name, value)
			if _, err := Load(); err == nil || !strings.Contains(err.Error(), name) {
				t.Errorf("%q: %v", value, err)
			}
		})
	}
}
