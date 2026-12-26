CREATE TABLE merchants (
    id         text PRIMARY KEY,
    name       text NOT NULL,
    email      text NOT NULL,
    sandbox    boolean NOT NULL DEFAULT false,
    created_at timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE api_keys (
    id           text PRIMARY KEY,
    merchant_id  text NOT NULL REFERENCES merchants,
    prefix       text NOT NULL,
    hash         bytea NOT NULL UNIQUE,
    created_at   timestamptz NOT NULL DEFAULT now(),
    last_used_at timestamptz,
    expires_at   timestamptz
);
CREATE INDEX ON api_keys (merchant_id);

CREATE TABLE sessions (
    hash        bytea PRIMARY KEY,
    merchant_id text NOT NULL REFERENCES merchants,
    expires_at  timestamptz NOT NULL
);

CREATE TABLE idempotency_keys (
    merchant_id  text NOT NULL REFERENCES merchants,
    key          text NOT NULL,
    request_hash bytea NOT NULL,
    status       int,
    response     bytea,
    created_at   timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (merchant_id, key)
);

CREATE TABLE payments (
    id              text PRIMARY KEY,
    merchant_id     text NOT NULL REFERENCES merchants,
    amount          bigint NOT NULL CHECK (amount > 0),
    currency        text NOT NULL,
    rail            text NOT NULL CHECK (rail IN ('simulator', 'sim_chain', 'anvil', 'sepolia')),
    status          text NOT NULL CHECK (status IN
        ('requires_confirmation', 'pending', 'succeeded', 'declined', 'failed', 'expired', 'reversed')),
    description     text NOT NULL DEFAULT '',
    payment_method  text NOT NULL DEFAULT '',
    failure_reason  text NOT NULL DEFAULT '',
    fee             bigint NOT NULL DEFAULT 0,
    refunded_amount bigint NOT NULL DEFAULT 0 CHECK (refunded_amount >= 0 AND refunded_amount <= amount),
    resolve_at      timestamptz,
    expires_at      timestamptz NOT NULL,
    created_at      timestamptz NOT NULL DEFAULT now(),
    updated_at      timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX ON payments (merchant_id, created_at DESC);
CREATE INDEX ON payments (status) WHERE status IN ('requires_confirmation', 'pending');

CREATE TABLE refunds (
    id          text PRIMARY KEY,
    merchant_id text NOT NULL REFERENCES merchants,
    payment_id  text NOT NULL REFERENCES payments,
    amount      bigint NOT NULL CHECK (amount > 0),
    reason      text NOT NULL DEFAULT '',
    created_at  timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX ON refunds (payment_id);

-- Ledger -------------------------------------------------------------------

CREATE TABLE ledger_accounts (
    id          bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    merchant_id text NOT NULL REFERENCES merchants,
    code        text NOT NULL,
    type        text NOT NULL CHECK (type IN ('asset', 'liability', 'revenue', 'expense')),
    currency    text NOT NULL,
    rail        text NOT NULL,
    UNIQUE (merchant_id, code, currency, rail)
);

CREATE TABLE journal_entries (
    id          bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    merchant_id text NOT NULL REFERENCES merchants,
    source_ref  text NOT NULL,
    description text NOT NULL,
    reverses_id bigint UNIQUE REFERENCES journal_entries,
    posted_at   timestamptz NOT NULL DEFAULT now(),
    created_xid xid8 NOT NULL DEFAULT pg_current_xact_id(),
    UNIQUE (merchant_id, source_ref)
);
CREATE INDEX ON journal_entries (merchant_id, id DESC);

CREATE TABLE journal_lines (
    id         bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    entry_id   bigint NOT NULL REFERENCES journal_entries,
    account_id bigint NOT NULL REFERENCES ledger_accounts,
    direction  text NOT NULL CHECK (direction IN ('debit', 'credit')),
    amount     bigint NOT NULL CHECK (amount > 0)
);
CREATE INDEX ON journal_lines (entry_id);
CREATE INDEX ON journal_lines (account_id);

CREATE FUNCTION reject_mutation() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    RAISE EXCEPTION '% is append-only', TG_TABLE_NAME;
END $$;

CREATE FUNCTION check_line_insert() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    PERFORM 1 FROM journal_entries e JOIN ledger_accounts a ON a.merchant_id = e.merchant_id
        WHERE e.id = NEW.entry_id AND a.id = NEW.account_id AND e.created_xid = pg_current_xact_id();
    IF NOT FOUND THEN
        RAISE EXCEPTION 'line must belong to an entry of the same merchant posted in this transaction';
    END IF;
    RETURN NEW;
END $$;

CREATE FUNCTION check_entry_balanced() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE
    n int;
    net numeric;
    currencies int;
BEGIN
    SELECT count(*),
           coalesce(sum(CASE l.direction WHEN 'debit' THEN l.amount ELSE -l.amount END), 0),
           count(DISTINCT (a.currency, a.rail))
      INTO n, net, currencies
      FROM journal_lines l JOIN ledger_accounts a ON a.id = l.account_id
     WHERE l.entry_id = NEW.id;
    IF n < 2 OR net <> 0 OR currencies <> 1 THEN
        RAISE EXCEPTION 'journal entry % is not balanced (lines=%, net=%, currencies=%)', NEW.id, n, net, currencies;
    END IF;
    RETURN NULL;
END $$;

CREATE TRIGGER journal_lines_insert BEFORE INSERT ON journal_lines
    FOR EACH ROW EXECUTE FUNCTION check_line_insert();
-- Every line is created with its entry, so checking once per entry at commit covers all lines.
CREATE CONSTRAINT TRIGGER journal_entries_balanced AFTER INSERT ON journal_entries
    DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION check_entry_balanced();

-- Events and webhooks ------------------------------------------------------

CREATE TABLE events (
    id          text PRIMARY KEY,
    merchant_id text NOT NULL REFERENCES merchants,
    type        text NOT NULL,
    data        jsonb NOT NULL,
    created_at  timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX ON events (merchant_id, created_at DESC);

CREATE TABLE webhook_endpoints (
    id              text PRIMARY KEY,
    merchant_id     text NOT NULL REFERENCES merchants,
    url             text NOT NULL,
    secret          bytea NOT NULL,
    previous_secret bytea,
    previous_until  timestamptz,
    enabled         boolean NOT NULL DEFAULT true,
    created_at      timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX ON webhook_endpoints (merchant_id);

CREATE TABLE webhook_deliveries (
    id              bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    event_id        text NOT NULL REFERENCES events,
    endpoint_id     text NOT NULL REFERENCES webhook_endpoints,
    status          text NOT NULL DEFAULT 'pending' CHECK (status IN ('pending', 'succeeded', 'failed')),
    attempts        int NOT NULL DEFAULT 0,
    next_attempt_at timestamptz NOT NULL DEFAULT now(),
    replay          boolean NOT NULL DEFAULT false,
    created_at      timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX ON webhook_deliveries (next_attempt_at) WHERE status = 'pending';
CREATE INDEX ON webhook_deliveries (endpoint_id, id DESC);

CREATE TABLE webhook_attempts (
    id           bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    delivery_id  bigint NOT NULL REFERENCES webhook_deliveries,
    status_code  int NOT NULL,
    error        text NOT NULL,
    duration_ms  int NOT NULL,
    attempted_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX ON webhook_attempts (delivery_id);

-- Processor, reconciliation, chain ----------------------------------------

-- What the processor or chain says happened, recorded independently of the ledger.
CREATE TABLE processor_records (
    ref         text PRIMARY KEY,
    merchant_id text NOT NULL REFERENCES merchants,
    amount      bigint NOT NULL,
    currency    text NOT NULL,
    rail        text NOT NULL,
    created_at  timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE reconciliation_runs (
    id          bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    merchant_id text NOT NULL REFERENCES merchants,
    checked     int NOT NULL,
    issues      jsonb NOT NULL,
    created_at  timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE crypto_payments (
    payment_id    text PRIMARY KEY REFERENCES payments,
    reference     bytea NOT NULL UNIQUE,
    contract      text NOT NULL,
    start_block   bigint NOT NULL,
    received      bigint NOT NULL DEFAULT 0,
    confirmations int NOT NULL DEFAULT 0,
    tx_hash       text NOT NULL DEFAULT '',
    block_number  bigint NOT NULL DEFAULT 0,
    final         boolean NOT NULL DEFAULT false
);

CREATE TABLE sim_chain_txs (
    hash      text PRIMARY KEY,
    reference bytea NOT NULL,
    amount    bigint NOT NULL,
    block     bigint NOT NULL
);

-- Operations ---------------------------------------------------------------

CREATE TABLE audit_log (
    id          bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    merchant_id text NOT NULL,
    actor       text NOT NULL,
    action      text NOT NULL,
    target      text NOT NULL,
    created_at  timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX ON audit_log (merchant_id, id DESC);

CREATE TABLE worker_heartbeat (
    id      boolean PRIMARY KEY DEFAULT true CHECK (id),
    seen_at timestamptz NOT NULL
);

DO $$
DECLARE t text;
BEGIN
    FOREACH t IN ARRAY ARRAY['journal_entries', 'journal_lines', 'ledger_accounts', 'audit_log'] LOOP
        EXECUTE format('CREATE TRIGGER %I_immutable BEFORE UPDATE OR DELETE ON %I
                        FOR EACH ROW EXECUTE FUNCTION reject_mutation()', t, t);
        EXECUTE format('CREATE TRIGGER %I_no_truncate BEFORE TRUNCATE ON %I
                        FOR EACH STATEMENT EXECUTE FUNCTION reject_mutation()', t, t);
    END LOOP;
END $$;
