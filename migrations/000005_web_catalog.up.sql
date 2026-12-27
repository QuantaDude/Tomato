BEGIN;
CREATE TABLE web_catalog_restaurants (
    restaurant_id UUID PRIMARY KEY REFERENCES restaurants(id) ON DELETE CASCADE,
    cuisine TEXT NOT NULL,
    rating NUMERIC(2,1) NOT NULL CHECK (rating BETWEEN 0 AND 5),
    eta_minutes_min INT NOT NULL CHECK (eta_minutes_min > 0),
    eta_minutes_max INT NOT NULL CHECK (eta_minutes_max >= eta_minutes_min),
    price_band TEXT NOT NULL CHECK (price_band IN ('₹','₹₹','₹₹₹')),
    sort INT NOT NULL
);
CREATE TABLE web_catalog_items (
    id UUID PRIMARY KEY,
    restaurant_id UUID NOT NULL REFERENCES restaurants(id) ON DELETE CASCADE,
    name TEXT NOT NULL,
    description TEXT NOT NULL DEFAULT '',
    price NUMERIC(12,2) NOT NULL CHECK (price >= 0),
    category TEXT NOT NULL,
    sort INT NOT NULL
);
CREATE INDEX web_catalog_items_restaurant_idx ON web_catalog_items(restaurant_id, category, sort);
COMMIT;
