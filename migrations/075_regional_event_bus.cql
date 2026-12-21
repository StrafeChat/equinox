-- Durable cross-region gateway event bus for independent regional Redis deployments.
-- Regional APIs append published gateway envelopes to 1-minute time buckets with
-- TimeUUID ordering and a 300-second TTL; each regional Stargate gateway tails the
-- buckets to deliver remote-region events locally and fences itself if Scylla quorum
-- is lost. Opt-in via REGIONAL_SCYLLA_EVENT_BUS=true (defaults false).
CREATE TABLE IF NOT EXISTS regional_gateway_events (
    bucket bigint,
    event_id timeuuid,
    channel text,
    payload blob,
    origin_region text,
    PRIMARY KEY (bucket, event_id)
) WITH CLUSTERING ORDER BY (event_id ASC);
