// Package config reads settings from the environment.
package config

import (
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"strconv"
	"time"
)

type ChainEndpoint struct{ RPCURL, Contract string }

type Config struct {
	DatabaseURL        string
	SecretKey          []byte
	Addr               string
	MetricsAddr        string
	AllowPrivateHooks  bool
	CookieSecure       bool
	TrustProxy         bool
	RateLimit          float64
	FeeBPS             int
	Confirmations      int
	SimBlockTime       time.Duration
	PendingDelay       time.Duration
	WebhookBaseDelay   time.Duration
	WebhookMaxAttempts int
	DemoWebhookURL     string
	DemoWebhookSecret  string
	Chains             map[string]ChainEndpoint
}

func Load() (Config, error) {
	var errs []error
	get := func(name, fallback string) string {
		if v := os.Getenv(name); v != "" {
			return v
		}
		return fallback
	}
	flag := func(name string, fallback bool) bool {
		v, err := strconv.ParseBool(get(name, strconv.FormatBool(fallback)))
		if err != nil {
			errs = append(errs, fmt.Errorf("%s must be true or false", name))
		}
		return v
	}
	number := func(name string, fallback, lowest, highest int) int {
		v, err := strconv.Atoi(get(name, strconv.Itoa(fallback)))
		if err != nil || v < lowest || v > highest {
			errs = append(errs, fmt.Errorf("%s must be between %d and %d", name, lowest, highest))
		}
		return v
	}
	duration := func(name string, fallback time.Duration) time.Duration {
		v, err := time.ParseDuration(get(name, fallback.String()))
		if err != nil || v <= 0 {
			errs = append(errs, fmt.Errorf("%s must be a positive duration", name))
		}
		return v
	}

	c := Config{
		DatabaseURL:        get("LG_DATABASE_URL", ""),
		Addr:               get("LG_ADDR", "127.0.0.1:8080"),
		MetricsAddr:        get("LG_METRICS_ADDR", "127.0.0.1:9090"),
		AllowPrivateHooks:  flag("LG_ALLOW_PRIVATE_WEBHOOKS", false),
		CookieSecure:       flag("LG_COOKIE_SECURE", true),
		TrustProxy:         flag("LG_TRUST_PROXY", false),
		RateLimit:          float64(number("LG_RATE_LIMIT", 20, 1, 100000)),
		FeeBPS:             number("LG_FEE_BPS", 250, 0, 9999),
		Confirmations:      number("LG_CONFIRMATIONS", 3, 1, 100),
		SimBlockTime:       duration("LG_SIM_BLOCK_TIME", 2*time.Second),
		PendingDelay:       duration("LG_PENDING_DELAY", 5*time.Second),
		WebhookBaseDelay:   duration("LG_WEBHOOK_BASE_DELAY", 5*time.Second),
		WebhookMaxAttempts: number("LG_WEBHOOK_MAX_ATTEMPTS", 8, 1, 30),
		DemoWebhookURL:     get("LG_DEMO_WEBHOOK_URL", ""),
		DemoWebhookSecret:  get("LG_DEMO_WEBHOOK_SECRET", ""),
		Chains:             map[string]ChainEndpoint{},
	}
	if c.DatabaseURL == "" {
		errs = append(errs, errors.New("LG_DATABASE_URL is required"))
	}
	key, err := base64.StdEncoding.DecodeString(os.Getenv("LG_SECRET_KEY"))
	if err != nil || len(key) != 32 {
		errs = append(errs, errors.New("LG_SECRET_KEY must be 32 random bytes in base64 (openssl rand -base64 32)"))
	}
	c.SecretKey = key
	for rail, prefix := range map[string]string{"anvil": "LG_ANVIL", "sepolia": "LG_SEPOLIA"} {
		e := ChainEndpoint{os.Getenv(prefix + "_RPC_URL"), os.Getenv(prefix + "_CONTRACT")}
		if (e.RPCURL == "") != (e.Contract == "") {
			errs = append(errs, fmt.Errorf("%s_RPC_URL and %s_CONTRACT must be set together", prefix, prefix))
		} else if e.RPCURL != "" {
			c.Chains[rail] = e
		}
	}
	return c, errors.Join(errs...)
}
