-- +goose Up

-- Which beers pour in a tulip rather than a pint glass, where that differs
-- from what the pour size says.
--
-- The tap signs above the taps mark a tulip pour with a T beside the size, so
-- whoever pours knows to reach for the other glass. The size comes from
-- Untappd, and a pour under 16oz goes in a tulip, so most beers need nothing
-- stored. This keeps the exceptions: a 16oz pour that goes in a tulip, or a
-- soda Untappd lists at 12oz that pours into a pint glass.
--
-- Like gluten reduced, it is kept by beer name and outlives the beer going
-- off tap. marks is a JSON object of beer name to true (tulip) or false (not),
-- matched ignoring only case and spacing.
CREATE TABLE app_menu_tulips (
    tenant_id  UUID PRIMARY KEY REFERENCES tenants(id) ON DELETE CASCADE,
    marks      JSONB NOT NULL DEFAULT '{}'::jsonb,
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

-- +goose Down
DROP TABLE IF EXISTS app_menu_tulips;
