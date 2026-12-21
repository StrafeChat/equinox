-- Durable cross-region LiveKit room placement authority.
-- Each active voice room is assigned to exactly one LiveKit region via global
-- SERIAL CAS at server-side room creation so every member across regions joins
-- the same SFU and exchanges E2EE call keys in one room.
-- Opt-in via REGIONAL_SCYLLA_VOICE_ROUTING=true (defaults false).
CREATE TABLE IF NOT EXISTS voice_room_routes (
    room_id bigint PRIMARY KEY,
    region text,
    generation bigint,
    assigned_at timestamp,
    updated_at timestamp
);
