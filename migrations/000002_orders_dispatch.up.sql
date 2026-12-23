BEGIN;

CREATE TABLE orders (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    customer_id UUID NOT NULL REFERENCES customers(id),
    restaurant_id UUID NOT NULL REFERENCES restaurants(id),
    assigned_rider_id UUID REFERENCES riders(id),
    idempotency_key TEXT NOT NULL,
    request_hash TEXT NOT NULL,            -- SHA-256 of the canonical request body
    status TEXT NOT NULL DEFAULT 'PLACED'
        CHECK (status IN ('PLACED', 'ACCEPTED', 'READY', 'PICKED_UP', 'DELIVERED', 'CANCELLED')),
    payment_status TEXT NOT NULL DEFAULT 'PENDING'
        CHECK (payment_status IN ('PENDING', 'SUCCEEDED', 'FAILED', 'REFUND_REQUIRED', 'REFUNDED')),
    items JSONB NOT NULL CHECK (jsonb_typeof(items) = 'array'),
    total NUMERIC(12,2) NOT NULL CHECK (total >= 0),
    delivery_lat DOUBLE PRECISION NOT NULL CHECK (delivery_lat BETWEEN -90 AND 90),
    delivery_lng DOUBLE PRECISION NOT NULL CHECK (delivery_lng BETWEEN -180 AND 180),
    promised_at TIMESTAMPTZ NOT NULL,      -- defines "late"
    ready_at TIMESTAMPTZ,                  -- dispatch queue order
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE (customer_id, idempotency_key),
    CONSTRAINT orders_rider_only_after_ready
        CHECK (assigned_rider_id IS NULL
               OR status IN ('READY', 'PICKED_UP', 'DELIVERED', 'CANCELLED')),
    CONSTRAINT orders_paid_before_accept
        CHECK (status IN ('PLACED', 'CANCELLED')
               OR payment_status IN ('SUCCEEDED', 'REFUNDED')),
    CONSTRAINT orders_ready_has_timestamp
        CHECK (status NOT IN ('READY', 'PICKED_UP', 'DELIVERED') OR ready_at IS NOT NULL)
);

CREATE INDEX orders_status_created_at_idx ON orders(status, created_at);
CREATE INDEX orders_customer_created_idx ON orders(customer_id, created_at DESC);
CREATE INDEX orders_restaurant_status_idx ON orders(restaurant_id, status);
CREATE INDEX orders_assigned_rider_idx ON orders(assigned_rider_id) WHERE assigned_rider_id IS NOT NULL;
-- reconciler: READY orders still waiting for a rider, oldest first
CREATE INDEX orders_awaiting_rider_idx ON orders(ready_at)
    WHERE status = 'READY' AND assigned_rider_id IS NULL;

CREATE TABLE offers (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    order_id UUID NOT NULL REFERENCES orders(id),
    rider_id UUID NOT NULL REFERENCES riders(id),
    status TEXT NOT NULL DEFAULT 'PENDING'
        CHECK (status IN ('PENDING', 'ACCEPTED', 'REJECTED', 'EXPIRED', 'CANCELLED')),
    expires_at TIMESTAMPTZ NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    responded_at TIMESTAMPTZ,
    CHECK (expires_at > created_at)
);

-- One live offer per order, and once accepted no second offer can go live.
CREATE UNIQUE INDEX offers_one_live_per_order_idx ON offers(order_id)
    WHERE status IN ('PENDING', 'ACCEPTED');
CREATE INDEX offers_rider_status_idx ON offers(rider_id, status, created_at DESC);
CREATE INDEX offers_expiry_idx ON offers(expires_at) WHERE status = 'PENDING';
-- dispatch: skip riders already offered this order recently
CREATE INDEX offers_order_rider_idx ON offers(order_id, rider_id, created_at DESC);

CREATE TABLE order_events (
    id BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    order_id UUID NOT NULL REFERENCES orders(id),
    event_type TEXT NOT NULL,
    actor_id UUID REFERENCES users(id),    -- NULL for system actions (dispatch, expiry)
    payload JSONB NOT NULL DEFAULT '{}'::jsonb,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX order_events_order_created_idx ON order_events(order_id, created_at);

CREATE TABLE payment_events (
    id BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    provider_event_id TEXT NOT NULL UNIQUE,
    order_id UUID NOT NULL REFERENCES orders(id),
    event_type TEXT NOT NULL,
    amount NUMERIC(12,2) NOT NULL CHECK (amount >= 0),
    payload_hash TEXT NOT NULL,
    received_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

COMMIT;
