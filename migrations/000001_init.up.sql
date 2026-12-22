BEGIN;
CREATE TABLE users (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    email TEXT NOT NULL UNIQUE,
    password_hash TEXT NOT NULL,
    role TEXT NOT NULL CHECK (role IN ('customer', 'restaurant', 'rider', 'admin')),
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE restaurants (
    id UUID PRIMARY KEY REFERENCES users(id),
    name TEXT NOT NULL,
    lat DOUBLE PRECISION NOT NULL CHECK (lat BETWEEN -90 AND 90),
    lng DOUBLE PRECISION NOT NULL CHECK (lng BETWEEN -180 AND 180),
    created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE customers (
    id UUID PRIMARY KEY REFERENCES users(id),
    name TEXT NOT NULL,
    -- default drop-off point when an order does not send one
    lat DOUBLE PRECISION CHECK (lat BETWEEN -90 AND 90),
    lng DOUBLE PRECISION CHECK (lng BETWEEN -180 AND 180),
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    CHECK ((lat IS NULL) = (lng IS NULL))
);

-- Rider locations live in Redis (GEO), not here.
-- reserved_orders = pending offers, active_orders = accepted and undelivered.
CREATE TABLE riders (
    id UUID PRIMARY KEY REFERENCES users(id),
    capacity INTEGER NOT NULL CHECK (capacity > 0),
    active_orders INTEGER NOT NULL DEFAULT 0 CHECK (active_orders >= 0),
    reserved_orders INTEGER NOT NULL DEFAULT 0 CHECK (reserved_orders >= 0),
    is_available BOOLEAN NOT NULL DEFAULT true,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    CONSTRAINT riders_within_capacity CHECK (active_orders + reserved_orders <= capacity)
);
COMMIT;
