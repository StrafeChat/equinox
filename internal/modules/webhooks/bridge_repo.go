package webhooks

import (
	"context"
	"time"

	"github.com/gocql/gocql"
	"github.com/scylladb/gocqlx/v3"
)

// BridgeStore is what bridges keep beyond their webhooks row: puppets, blocks, the external
// message id map and the consent choices. Every map row carries a TTL; puppets carry one that
// every use renews.
type BridgeStore interface {
	ListByApplication(ctx context.Context, appID int64) ([]int64, error)
	// BridgeIDsBySpace is the ids of a space's bridges (type 4 rows of webhooks_by_space),
	// without loading its webhooks.
	BridgeIDsBySpace(ctx context.Context, spaceID int64) ([]int64, error)

	GetPuppet(ctx context.Context, bridgeID int64, externalUserID string) (*Puppet, error)
	GetPuppetByID(ctx context.Context, puppetID int64) (*Puppet, error)
	// PutPuppet writes the whole row (and its id lookup) with ttl.
	PutPuppet(ctx context.Context, p *Puppet, ttl time.Duration) error
	DeletePuppet(ctx context.Context, p *Puppet) error
	// DeletePuppets forgets every puppet of a bridge (the bridge is going).
	DeletePuppets(ctx context.Context, bridgeID int64) error

	GetBlock(ctx context.Context, bridgeID int64, externalUserID string) (*Block, error)
	PutBlock(ctx context.Context, b *Block) error
	DeleteBlock(ctx context.Context, bridgeID int64, externalUserID string) error
	ListBlocks(ctx context.Context, bridgeID int64, limit int) ([]Block, error)
	DeleteBlocks(ctx context.Context, bridgeID int64) error

	// ClaimMap claims (bridge, external id, part) for a message with a lightweight
	// transaction; when it is taken, existing is what holds it.
	ClaimMap(ctx context.Context, e *MapEntry, ttl time.Duration) (existing *MapEntry, claimed bool, err error)
	// IndexMap writes an entry's lookups (by message, by bridge, by author when outbound).
	IndexMap(ctx context.Context, e *MapEntry, ttl time.Duration) error
	// ReleaseMap gives a claim back (the send it named failed).
	ReleaseMap(ctx context.Context, bridgeID int64, externalID string, part int) error
	LookupExternal(ctx context.Context, bridgeID int64, externalID string) ([]MapEntry, error)
	LookupMessage(ctx context.Context, roomID, msgID int64) ([]MapEntry, error)
	ListAuthorCopies(ctx context.Context, bridgeID, userID int64) ([]MapEntry, error)
	// ListOutbound is every Strafe message the driver copied out (with its author), from the
	// by-bridge index: what a space switching to opt-in turns into BRIDGE_OPTOUTs.
	ListOutbound(ctx context.Context, bridgeID int64) ([]MapEntry, error)
	// DeletePuppetMap / DeleteBridgeMap remove entries at once rather than at their TTL.
	DeletePuppetMap(ctx context.Context, bridgeID, puppetID int64) error
	DeleteBridgeMap(ctx context.Context, bridgeID int64) error

	// Consent: a space's per-person choices ('allow' | 'deny'), its mode ('' = opt-out |
	// 'optin'), and a person's account default ('' | 'deny' | 'allow').
	SpaceConsent(ctx context.Context, spaceID int64) (map[int64]string, error)
	SetSpaceConsent(ctx context.Context, spaceID, userID int64, state string) error
	SpaceMode(ctx context.Context, spaceID int64) (string, error)
	SetSpaceMode(ctx context.Context, spaceID int64, mode string) error
	UserDefault(ctx context.Context, userID int64) (string, error)
	SetUserDefault(ctx context.Context, userID int64, v string) error
}

type bridgeStore struct{ session gocqlx.Session }

// NewBridgeStore is the Scylla store.
func NewBridgeStore(session gocqlx.Session) BridgeStore { return &bridgeStore{session: session} }

func ttlSeconds(d time.Duration) int {
	s := int(d / time.Second)
	if s <= 0 {
		s = 1
	}
	return s
}

func (r *bridgeStore) q(ctx context.Context, stmt string, args ...interface{}) *gocql.Query {
	return r.session.Session.Query(stmt, args...).WithContext(ctx)
}

func (r *bridgeStore) ListByApplication(ctx context.Context, appID int64) ([]int64, error) {
	iter := r.q(ctx, "SELECT id FROM webhooks_by_application WHERE application_id = ?", appID).Iter()
	var out []int64
	var v int64
	for iter.Scan(&v) {
		out = append(out, v)
	}
	return out, iter.Close()
}

func (r *bridgeStore) BridgeIDsBySpace(ctx context.Context, spaceID int64) ([]int64, error) {
	iter := r.q(ctx, "SELECT id, type FROM webhooks_by_space WHERE space_id = ?", spaceID).Iter()
	var out []int64
	var v int64
	var typ int
	for iter.Scan(&v, &typ) {
		if typ == TypeBridge {
			out = append(out, v)
		}
	}
	return out, iter.Close()
}

const puppetCols = "bridge_id, external_user_id, puppet_id, name, avatar, bot, profile_url, last_seen_at, lookalike_id, lookalike_name"

func scanPuppet(q *gocql.Query) (*Puppet, error) {
	var p Puppet
	var lastSeen time.Time
	err := q.Scan(&p.BridgeID, &p.ExternalUserID, &p.PuppetID, &p.Name, &p.Avatar, &p.Bot, &p.ProfileURL, &lastSeen, &p.LookalikeID, &p.LookalikeName)
	if err == gocql.ErrNotFound {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	p.LastSeenAt = lastSeen
	if p.PuppetID == 0 {
		return nil, nil
	}
	return &p, nil
}

func (r *bridgeStore) GetPuppet(ctx context.Context, bridgeID int64, ext string) (*Puppet, error) {
	return scanPuppet(r.q(ctx, "SELECT "+puppetCols+" FROM bridge_puppets WHERE bridge_id = ? AND external_user_id = ?", bridgeID, ext))
}

func (r *bridgeStore) GetPuppetByID(ctx context.Context, puppetID int64) (*Puppet, error) {
	var bridgeID int64
	var ext string
	if err := r.q(ctx, "SELECT bridge_id, external_user_id FROM bridge_puppets_by_id WHERE puppet_id = ?", puppetID).Scan(&bridgeID, &ext); err != nil {
		if err == gocql.ErrNotFound {
			return nil, nil
		}
		return nil, err
	}
	p, err := r.GetPuppet(ctx, bridgeID, ext)
	if err != nil || p == nil || p.PuppetID != puppetID {
		return nil, err
	}
	return p, nil
}

func (r *bridgeStore) PutPuppet(ctx context.Context, p *Puppet, ttl time.Duration) error {
	b := r.session.Session.NewBatch(gocql.UnloggedBatch).WithContext(ctx)
	b.Query("INSERT INTO bridge_puppets ("+puppetCols+") VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?) USING TTL ?",
		p.BridgeID, p.ExternalUserID, p.PuppetID, p.Name, p.Avatar, p.Bot, p.ProfileURL, p.LastSeenAt, p.LookalikeID, p.LookalikeName, ttlSeconds(ttl))
	b.Query("INSERT INTO bridge_puppets_by_id (puppet_id, bridge_id, external_user_id) VALUES (?, ?, ?) USING TTL ?",
		p.PuppetID, p.BridgeID, p.ExternalUserID, ttlSeconds(ttl))
	return r.session.Session.ExecuteBatch(b)
}

func (r *bridgeStore) DeletePuppet(ctx context.Context, p *Puppet) error {
	b := r.session.Session.NewBatch(gocql.LoggedBatch).WithContext(ctx)
	b.Query("DELETE FROM bridge_puppets WHERE bridge_id = ? AND external_user_id = ?", p.BridgeID, p.ExternalUserID)
	b.Query("DELETE FROM bridge_puppets_by_id WHERE puppet_id = ?", p.PuppetID)
	return r.session.Session.ExecuteBatch(b)
}

func (r *bridgeStore) DeletePuppets(ctx context.Context, bridgeID int64) error {
	iter := r.q(ctx, "SELECT puppet_id FROM bridge_puppets WHERE bridge_id = ?", bridgeID).Iter()
	var ids []int64
	var v int64
	for iter.Scan(&v) {
		ids = append(ids, v)
	}
	if err := iter.Close(); err != nil {
		return err
	}
	for _, pid := range ids {
		if err := r.q(ctx, "DELETE FROM bridge_puppets_by_id WHERE puppet_id = ?", pid).Exec(); err != nil {
			return err
		}
	}
	return r.q(ctx, "DELETE FROM bridge_puppets WHERE bridge_id = ?", bridgeID).Exec()
}

const blockCols = "bridge_id, external_user_id, puppet_id, name, blocked_at, blocked_by, reason"

func scanBlock(scan func(dest ...interface{}) bool) (Block, bool) {
	var b Block
	ok := scan(&b.BridgeID, &b.ExternalUserID, &b.PuppetID, &b.Name, &b.BlockedAt, &b.BlockedBy, &b.Reason)
	return b, ok
}

func (r *bridgeStore) GetBlock(ctx context.Context, bridgeID int64, ext string) (*Block, error) {
	iter := r.q(ctx, "SELECT "+blockCols+" FROM bridge_blocks WHERE bridge_id = ? AND external_user_id = ?", bridgeID, ext).Iter()
	b, ok := scanBlock(iter.Scan)
	if err := iter.Close(); err != nil {
		return nil, err
	}
	if !ok {
		return nil, nil
	}
	return &b, nil
}

func (r *bridgeStore) PutBlock(ctx context.Context, b *Block) error {
	return r.q(ctx, "INSERT INTO bridge_blocks ("+blockCols+") VALUES (?, ?, ?, ?, ?, ?, ?)",
		b.BridgeID, b.ExternalUserID, b.PuppetID, b.Name, b.BlockedAt, b.BlockedBy, b.Reason).Exec()
}

func (r *bridgeStore) DeleteBlock(ctx context.Context, bridgeID int64, ext string) error {
	return r.q(ctx, "DELETE FROM bridge_blocks WHERE bridge_id = ? AND external_user_id = ?", bridgeID, ext).Exec()
}

func (r *bridgeStore) ListBlocks(ctx context.Context, bridgeID int64, limit int) ([]Block, error) {
	iter := r.q(ctx, "SELECT "+blockCols+" FROM bridge_blocks WHERE bridge_id = ? LIMIT ?", bridgeID, limit).Iter()
	var out []Block
	for {
		b, ok := scanBlock(iter.Scan)
		if !ok {
			break
		}
		out = append(out, b)
	}
	return out, iter.Close()
}

func (r *bridgeStore) DeleteBlocks(ctx context.Context, bridgeID int64) error {
	return r.q(ctx, "DELETE FROM bridge_blocks WHERE bridge_id = ?", bridgeID).Exec()
}

func (r *bridgeStore) ClaimMap(ctx context.Context, e *MapEntry, ttl time.Duration) (*MapEntry, bool, error) {
	prev := map[string]interface{}{}
	applied, err := r.q(ctx, `INSERT INTO bridge_message_map (bridge_id, external_message_id, part, room_id, message_id, direction, puppet_id)
		VALUES (?, ?, ?, ?, ?, ?, ?) IF NOT EXISTS USING TTL ?`,
		e.BridgeID, e.ExternalMessageID, e.Part, e.RoomID, e.MessageID, e.Direction, e.PuppetID, ttlSeconds(ttl)).
		SerialConsistency(gocql.LocalSerial).
		MapScanCAS(prev)
	if err != nil {
		return nil, false, err
	}
	if applied {
		return nil, true, nil
	}
	// The conditional insert lost: prev is the row that holds the key.
	out := &MapEntry{BridgeID: e.BridgeID, ExternalMessageID: e.ExternalMessageID, Part: e.Part}
	out.RoomID, _ = prev["room_id"].(int64)
	out.MessageID, _ = prev["message_id"].(int64)
	out.PuppetID, _ = prev["puppet_id"].(int64)
	out.Direction, _ = prev["direction"].(string)
	return out, false, nil
}

func (r *bridgeStore) IndexMap(ctx context.Context, e *MapEntry, ttl time.Duration) error {
	t := ttlSeconds(ttl)
	b := r.session.Session.NewBatch(gocql.UnloggedBatch).WithContext(ctx)
	b.Query(`INSERT INTO bridge_message_map_by_message (room_id, message_id, bridge_id, external_message_id, part) VALUES (?, ?, ?, ?, ?) USING TTL ?`,
		e.RoomID, e.MessageID, e.BridgeID, e.ExternalMessageID, e.Part, t)
	b.Query(`INSERT INTO bridge_message_map_by_bridge (bridge_id, puppet_id, message_id, external_message_id, part, room_id, user_id) VALUES (?, ?, ?, ?, ?, ?, ?) USING TTL ?`,
		e.BridgeID, e.PuppetID, e.MessageID, e.ExternalMessageID, e.Part, e.RoomID, e.UserID, t)
	if e.Direction == DirectionOutbound && e.UserID != 0 {
		b.Query(`INSERT INTO bridge_message_map_by_author (bridge_id, user_id, message_id, external_message_id, part) VALUES (?, ?, ?, ?, ?) USING TTL ?`,
			e.BridgeID, e.UserID, e.MessageID, e.ExternalMessageID, e.Part, t)
	}
	return r.session.Session.ExecuteBatch(b)
}

func (r *bridgeStore) ReleaseMap(ctx context.Context, bridgeID int64, ext string, part int) error {
	return r.q(ctx, "DELETE FROM bridge_message_map WHERE bridge_id = ? AND external_message_id = ? AND part = ?", bridgeID, ext, part).Exec()
}

func (r *bridgeStore) LookupExternal(ctx context.Context, bridgeID int64, ext string) ([]MapEntry, error) {
	iter := r.q(ctx, "SELECT part, room_id, message_id, direction, puppet_id FROM bridge_message_map WHERE bridge_id = ? AND external_message_id = ?", bridgeID, ext).Iter()
	var out []MapEntry
	var e MapEntry
	for iter.Scan(&e.Part, &e.RoomID, &e.MessageID, &e.Direction, &e.PuppetID) {
		e.BridgeID, e.ExternalMessageID = bridgeID, ext
		out = append(out, e)
		e = MapEntry{}
	}
	return out, iter.Close()
}

func (r *bridgeStore) LookupMessage(ctx context.Context, roomID, msgID int64) ([]MapEntry, error) {
	iter := r.q(ctx, "SELECT bridge_id, external_message_id, part FROM bridge_message_map_by_message WHERE room_id = ? AND message_id = ?", roomID, msgID).Iter()
	var out []MapEntry
	var e MapEntry
	for iter.Scan(&e.BridgeID, &e.ExternalMessageID, &e.Part) {
		e.RoomID, e.MessageID = roomID, msgID
		out = append(out, e)
		e = MapEntry{}
	}
	return out, iter.Close()
}

func (r *bridgeStore) ListAuthorCopies(ctx context.Context, bridgeID, userID int64) ([]MapEntry, error) {
	iter := r.q(ctx, "SELECT message_id, external_message_id, part FROM bridge_message_map_by_author WHERE bridge_id = ? AND user_id = ?", bridgeID, userID).Iter()
	var out []MapEntry
	var e MapEntry
	for iter.Scan(&e.MessageID, &e.ExternalMessageID, &e.Part) {
		e.BridgeID, e.UserID, e.Direction = bridgeID, userID, DirectionOutbound
		out = append(out, e)
		e = MapEntry{}
	}
	return out, iter.Close()
}

func (r *bridgeStore) ListOutbound(ctx context.Context, bridgeID int64) ([]MapEntry, error) {
	rows, err := r.scanByBridge(r.q(ctx, "SELECT puppet_id, message_id, external_message_id, part, room_id, user_id FROM bridge_message_map_by_bridge WHERE bridge_id = ? AND puppet_id = 0", bridgeID).Iter(), bridgeID)
	for i := range rows {
		rows[i].Direction = DirectionOutbound
	}
	return rows, err
}

// deleteIndexed removes the entries a by_bridge scan returned from the other tables.
func (r *bridgeStore) deleteIndexed(ctx context.Context, bridgeID int64, rows []MapEntry) error {
	authors := map[int64]bool{}
	for _, e := range rows {
		b := r.session.Session.NewBatch(gocql.UnloggedBatch).WithContext(ctx)
		b.Query("DELETE FROM bridge_message_map WHERE bridge_id = ? AND external_message_id = ? AND part = ?", bridgeID, e.ExternalMessageID, e.Part)
		b.Query("DELETE FROM bridge_message_map_by_message WHERE room_id = ? AND message_id = ? AND bridge_id = ? AND external_message_id = ? AND part = ?",
			e.RoomID, e.MessageID, bridgeID, e.ExternalMessageID, e.Part)
		if err := r.session.Session.ExecuteBatch(b); err != nil {
			return err
		}
		if e.UserID != 0 {
			authors[e.UserID] = true
		}
	}
	for uid := range authors {
		if err := r.q(ctx, "DELETE FROM bridge_message_map_by_author WHERE bridge_id = ? AND user_id = ?", bridgeID, uid).Exec(); err != nil {
			return err
		}
	}
	return nil
}

func (r *bridgeStore) scanByBridge(iter *gocql.Iter, bridgeID int64) ([]MapEntry, error) {
	var out []MapEntry
	var e MapEntry
	for iter.Scan(&e.PuppetID, &e.MessageID, &e.ExternalMessageID, &e.Part, &e.RoomID, &e.UserID) {
		e.BridgeID = bridgeID
		out = append(out, e)
		e = MapEntry{}
	}
	return out, iter.Close()
}

func (r *bridgeStore) DeletePuppetMap(ctx context.Context, bridgeID, puppetID int64) error {
	rows, err := r.scanByBridge(r.q(ctx, "SELECT puppet_id, message_id, external_message_id, part, room_id, user_id FROM bridge_message_map_by_bridge WHERE bridge_id = ? AND puppet_id = ?", bridgeID, puppetID).Iter(), bridgeID)
	if err != nil {
		return err
	}
	if err := r.deleteIndexed(ctx, bridgeID, rows); err != nil {
		return err
	}
	return r.q(ctx, "DELETE FROM bridge_message_map_by_bridge WHERE bridge_id = ? AND puppet_id = ?", bridgeID, puppetID).Exec()
}

func (r *bridgeStore) DeleteBridgeMap(ctx context.Context, bridgeID int64) error {
	rows, err := r.scanByBridge(r.q(ctx, "SELECT puppet_id, message_id, external_message_id, part, room_id, user_id FROM bridge_message_map_by_bridge WHERE bridge_id = ?", bridgeID).Iter(), bridgeID)
	if err != nil {
		return err
	}
	if err := r.deleteIndexed(ctx, bridgeID, rows); err != nil {
		return err
	}
	return r.q(ctx, "DELETE FROM bridge_message_map_by_bridge WHERE bridge_id = ?", bridgeID).Exec()
}

func (r *bridgeStore) SpaceConsent(ctx context.Context, spaceID int64) (map[int64]string, error) {
	iter := r.q(ctx, "SELECT user_id, state FROM bridge_consent WHERE space_id = ?", spaceID).Iter()
	out := map[int64]string{}
	var uid int64
	var st string
	for iter.Scan(&uid, &st) {
		out[uid] = st
	}
	return out, iter.Close()
}

func (r *bridgeStore) SetSpaceConsent(ctx context.Context, spaceID, userID int64, state string) error {
	if state == "" {
		return r.q(ctx, "DELETE FROM bridge_consent WHERE space_id = ? AND user_id = ?", spaceID, userID).Exec()
	}
	return r.q(ctx, "INSERT INTO bridge_consent (space_id, user_id, state, updated_at) VALUES (?, ?, ?, ?)", spaceID, userID, state, time.Now().UTC()).Exec()
}

func (r *bridgeStore) SpaceMode(ctx context.Context, spaceID int64) (string, error) {
	var mode *string
	if err := r.q(ctx, "SELECT bridge_consent_mode FROM spaces WHERE id = ?", spaceID).Scan(&mode); err != nil {
		if err == gocql.ErrNotFound {
			return "", nil
		}
		return "", err
	}
	if mode == nil {
		return "", nil
	}
	return *mode, nil
}

// SetSpaceMode writes the column on a space row the caller has just read (a blind UPDATE on a
// deleted id would recreate a partial row).
func (r *bridgeStore) SetSpaceMode(ctx context.Context, spaceID int64, mode string) error {
	var v interface{}
	if mode != "" {
		v = mode
	}
	_, err := r.q(ctx, "UPDATE spaces SET bridge_consent_mode = ? WHERE id = ? IF EXISTS", v, spaceID).SerialConsistency(gocql.LocalSerial).MapScanCAS(map[string]interface{}{})
	return err
}

func (r *bridgeStore) UserDefault(ctx context.Context, userID int64) (string, error) {
	var v *string
	if err := r.q(ctx, "SELECT bridge_consent FROM users WHERE id = ?", userID).Scan(&v); err != nil {
		if err == gocql.ErrNotFound {
			return "", nil
		}
		return "", err
	}
	if v == nil {
		return "", nil
	}
	return *v, nil
}

// SetUserDefault writes only an existing row (IF EXISTS): an account deleted meanwhile must
// not come back as a partial row.
func (r *bridgeStore) SetUserDefault(ctx context.Context, userID int64, v string) error {
	var val interface{}
	if v != "" {
		val = v
	}
	_, err := r.q(ctx, "UPDATE users SET bridge_consent = ? WHERE id = ? IF EXISTS", val, userID).SerialConsistency(gocql.LocalSerial).MapScanCAS(map[string]interface{}{})
	return err
}
