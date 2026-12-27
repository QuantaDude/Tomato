BEGIN;
-- only the catalog tables drop; the seeded users and restaurants are
-- ordinary rows and stay, so live orders keep their references
DROP TABLE web_catalog_items;
DROP TABLE web_catalog_restaurants;
COMMIT;
