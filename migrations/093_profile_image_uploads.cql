-- Close the image-install window using the same Paxos partition as the swaps,
-- before a separate account/space cascade deletes the owner row.
ALTER TABLE users ADD profile_media_closed boolean;

-- Only objects allocated by this version, never a catalogue/backfill of legacy URLs.
-- A failed or interrupted deletion leaves its key available for owner teardown.
CREATE TABLE IF NOT EXISTS profile_image_uploads (
    owner_id bigint,
    slot text,
    object_key text,
    PRIMARY KEY ((owner_id, slot), object_key)
);

-- Retry only explicit retirements. No listing or age-based collection of Nebula.
CREATE TABLE IF NOT EXISTS profile_image_retirements (
    bucket int,
    object_key text,
    owner_id bigint,
    slot text,
    PRIMARY KEY (bucket, object_key)
);
