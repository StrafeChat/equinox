-- The permissions an application's bot asks for when someone adds it to a space from inside
-- the app (its profile's "Add to Space", Discover, the user menu): the developer's default
-- install link. Null/0 asks for none, as before.
ALTER TABLE applications ADD install_permissions bigint;
