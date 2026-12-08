-- Themes on Discover: a theme someone made, submitted for the instance's directory. Its
-- listing (status, description as tagline, tags, review) is a discover_listings row of kind
-- 'theme', so themes go through the same administrator queue as spaces and bots; this table
-- holds what the theme is. One partition, like the listings it belongs to: an instance
-- directory holds hundreds of themes, not millions. css is checked to load nothing
-- (internal/themecss) before it is stored.
CREATE TABLE IF NOT EXISTS discover_themes (
    bucket int,
    id bigint,
    author_id bigint,
    name text,
    appearance text,
    colors map<text, text>,
    css text,
    created_at timestamp,
    updated_at timestamp,
    PRIMARY KEY ((bucket), id)
);
