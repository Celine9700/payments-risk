-- Store money as whole minor units (bigint) and times as UTC timestamps (timestamptz).

CREATE TABLE identities (
    id          text PRIMARY KEY,
    institution text NOT NULL,
    can_create  boolean NOT NULL DEFAULT false,
    can_review  boolean NOT NULL DEFAULT false,
    can_operate boolean NOT NULL DEFAULT false
);

CREATE TABLE sessions (
    token_hash bytea PRIMARY KEY,
    identity   text NOT NULL REFERENCES identities,
    expires_at timestamptz NOT NULL
);

CREATE TABLE payments (
    id           uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    institution  text NOT NULL,
    idem_key     text NOT NULL,
    customer     text NOT NULL,
    payee        text NOT NULL,
    currency     text NOT NULL CHECK (currency ~ '^[A-Z]{3}$'),
    amount_minor bigint NOT NULL CHECK (amount_minor > 0),
    created_by   text NOT NULL REFERENCES identities,
    created_at   timestamptz NOT NULL DEFAULT now(),
    state        text NOT NULL DEFAULT 'pending_approval' CHECK (state IN
        ('pending_approval','approved','submitting','unknown','accepted',
         'settled','returned','rejected','manual_review')),
    UNIQUE (institution, idem_key),
    UNIQUE (id, created_by)
);

-- The composite key ties the creator to the payment so CHECK can block self-approval.
CREATE TABLE approvals (
    payment_id uuid NOT NULL,
    creator    text NOT NULL,
    reviewer   text NOT NULL REFERENCES identities,
    at         timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (payment_id, reviewer),
    FOREIGN KEY (payment_id, creator) REFERENCES payments (id, created_by),
    CHECK (reviewer <> creator)
);

CREATE TABLE payment_history (
    id         bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    payment_id uuid NOT NULL REFERENCES payments,
    at         timestamptz NOT NULL DEFAULT clock_timestamp(),
    from_state text,
    to_state   text NOT NULL,
    actor      text NOT NULL,
    detail     text NOT NULL
);
CREATE INDEX ON payment_history (payment_id);

-- Each approved payment gets one row. Retries keep the same payment ID as the provider key.
CREATE TABLE outbox (
    payment_id  uuid PRIMARY KEY REFERENCES payments,
    submissions int NOT NULL DEFAULT 0,
    checks      int NOT NULL DEFAULT 0,
    next_at     timestamptz NOT NULL DEFAULT now(),
    lease_token uuid,
    lease_until timestamptz,
    closed_at   timestamptz
);
CREATE INDEX ON outbox (next_at) WHERE closed_at IS NULL;

CREATE TABLE provider_events (
    provider     text NOT NULL,
    event_id     text NOT NULL,
    provider_key text NOT NULL,
    payment_id   uuid REFERENCES payments,
    type         text NOT NULL CHECK (type IN ('accepted','settled','returned','rejected')),
    currency     text NOT NULL,
    amount_minor bigint NOT NULL CHECK (amount_minor > 0),
    raw          text NOT NULL,
    received_at  timestamptz NOT NULL DEFAULT clock_timestamp(),
    PRIMARY KEY (provider, event_id)
);
CREATE INDEX ON provider_events (payment_id);

CREATE TABLE journal_entries (
    id         bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    payment_id uuid NOT NULL REFERENCES payments,
    effect     text NOT NULL CHECK (effect IN ('settlement','return')),
    reverses   bigint UNIQUE REFERENCES journal_entries,
    source     text NOT NULL,
    posted_at  timestamptz NOT NULL DEFAULT clock_timestamp(),
    UNIQUE (payment_id, effect),
    CHECK ((effect = 'return') = (reverses IS NOT NULL))
);

CREATE TABLE journal_lines (
    entry_id     bigint NOT NULL REFERENCES journal_entries,
    side         text NOT NULL CHECK (side IN ('debit','credit')),
    account      text NOT NULL,
    currency     text NOT NULL,
    amount_minor bigint NOT NULL CHECK (amount_minor > 0),
    PRIMARY KEY (entry_id, side)
);

-- At commit, require one debit and one credit, each for the full payment amount.
CREATE FUNCTION check_entry_balanced() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE
    eid bigint := (to_jsonb(NEW) ->> TG_ARGV[0])::bigint;
    ok  boolean;
BEGIN
    SELECT count(l.side) = 2 AND count(DISTINCT l.side) = 2
           AND bool_and(l.amount_minor = p.amount_minor AND l.currency = p.currency)
      INTO ok
      FROM journal_entries e
      JOIN payments p ON p.id = e.payment_id
      LEFT JOIN journal_lines l ON l.entry_id = e.id
     WHERE e.id = eid;
    IF ok IS NOT TRUE THEN
        RAISE EXCEPTION 'journal entry % is not balanced', eid USING ERRCODE = 'check_violation';
    END IF;
    RETURN NULL;
END $$;
CREATE CONSTRAINT TRIGGER entry_balanced AFTER INSERT ON journal_entries
    DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION check_entry_balanced('id');
CREATE CONSTRAINT TRIGGER lines_balanced AFTER INSERT ON journal_lines
    DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION check_entry_balanced('entry_id');

CREATE TABLE exceptions (
    id          bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    dedupe_key  text NOT NULL UNIQUE,
    kind        text NOT NULL,
    payment_id  uuid REFERENCES payments,
    provider    text,
    event_id    text,
    detail      jsonb NOT NULL,
    opened_at   timestamptz NOT NULL DEFAULT clock_timestamp(),
    resolved_at timestamptz,
    FOREIGN KEY (provider, event_id) REFERENCES provider_events
);
CREATE INDEX ON exceptions (payment_id);

CREATE TABLE pilot_control (
    one    boolean PRIMARY KEY DEFAULT true CHECK (one),
    paused boolean NOT NULL
);
INSERT INTO pilot_control (paused) VALUES (false);

CREATE TABLE control_log (
    id       bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    at       timestamptz NOT NULL DEFAULT clock_timestamp(),
    actor    text NOT NULL,
    paused   boolean NOT NULL,
    reason   text NOT NULL,
    evidence jsonb
);

CREATE TABLE risk_observations (
    id          bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    metric      text NOT NULL,
    value       bigint NOT NULL,
    source      text NOT NULL,
    observed_at timestamptz NOT NULL,
    recorded_at timestamptz NOT NULL DEFAULT clock_timestamp()
);

CREATE FUNCTION reject_change() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    RAISE EXCEPTION '% rows are immutable', TG_TABLE_NAME USING ERRCODE = 'restrict_violation';
END $$;
DO $$
DECLARE t text;
BEGIN
    FOREACH t IN ARRAY ARRAY['journal_entries','journal_lines','provider_events','approvals',
                             'payment_history','control_log','risk_observations'] LOOP
        EXECUTE format('CREATE TRIGGER immutable BEFORE UPDATE OR DELETE OR TRUNCATE ON %I
                        FOR EACH STATEMENT EXECUTE FUNCTION reject_change()', t);
    END LOOP;
END $$;

-- Check the provider's events against the journal independently.
CREATE VIEW reconciliation AS
SELECT r.*,
       CASE WHEN open_exceptions > 0 THEN 'exception'
            WHEN state = 'rejected' AND entries = 0 AND settled_event_minor IS NULL THEN 'matched'
            WHEN entries = 0 AND settled_event_minor IS NULL AND returned_event_minor IS NULL THEN 'pending'
            WHEN settled_event_minor = amount_minor
             AND entries = 1 + (returned_event_minor IS NOT NULL)::int
             AND payee_net_minor = settled_event_minor - COALESCE(returned_event_minor, 0) THEN 'matched'
            ELSE 'break' END AS status
FROM (
    SELECT p.id AS payment_id, p.institution, p.created_at, p.state, p.currency, p.amount_minor,
           (SELECT max(amount_minor) FROM provider_events e WHERE e.payment_id = p.id AND type = 'settled')  AS settled_event_minor,
           (SELECT max(amount_minor) FROM provider_events e WHERE e.payment_id = p.id AND type = 'returned') AS returned_event_minor,
           (SELECT count(*) FROM journal_entries j WHERE j.payment_id = p.id) AS entries,
           (SELECT COALESCE(sum(CASE side WHEN 'credit' THEN l.amount_minor ELSE -l.amount_minor END), 0)
              FROM journal_entries j JOIN journal_lines l ON l.entry_id = j.id
             WHERE j.payment_id = p.id AND l.account = 'payee:' || p.payee) AS payee_net_minor,
           (SELECT count(*) FROM exceptions x WHERE x.payment_id = p.id AND resolved_at IS NULL) AS open_exceptions
    FROM payments p) r;

-- Roles are cluster-wide, so another database may have created them already.
DO $$ BEGIN CREATE ROLE pilot_app LOGIN;  EXCEPTION WHEN duplicate_object OR unique_violation THEN NULL; END $$;
DO $$ BEGIN CREATE ROLE pilot_dash LOGIN; EXCEPTION WHEN duplicate_object OR unique_violation THEN NULL; END $$;

GRANT SELECT ON ALL TABLES IN SCHEMA public TO pilot_app;
GRANT INSERT ON payments, approvals, payment_history, outbox, provider_events, journal_entries,
    journal_lines, exceptions, control_log, risk_observations TO pilot_app;
GRANT UPDATE (state) ON payments TO pilot_app;
GRANT UPDATE (submissions, checks, next_at, lease_token, lease_until, closed_at) ON outbox TO pilot_app;
GRANT UPDATE (resolved_at) ON exceptions TO pilot_app;
GRANT UPDATE (paused) ON pilot_control TO pilot_app;

GRANT SELECT ON payments, approvals, payment_history, outbox, provider_events, journal_entries,
    journal_lines, exceptions, pilot_control, control_log, risk_observations, reconciliation TO pilot_dash;
