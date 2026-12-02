-- Forum rooms (Discord's forum channels) and link rooms (Fluxer's link channels).
--
-- A forum room (type 7) has posts and no messages of its own: each post is a public thread
-- (type 6) whose parent is the forum. rooms.forum is the forum's settings and rooms.post a
-- post's own data (applied tags, pinned), each a JSON document (rooms/forum.go). A link room
-- (type 8) is only a URL, rooms.link_url, that clients open when it is clicked. All additive.

ALTER TABLE rooms ADD link_url text;
ALTER TABLE rooms ADD forum text;
ALTER TABLE rooms ADD post text;
