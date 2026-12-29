package messages

import (
	"context"
	"errors"
	"math"
	"strings"
	"time"

	"github.com/gocql/gocql"
	"github.com/scylladb/gocqlx/v3"
	"github.com/scylladb/gocqlx/v3/table"
)

var messagesTable = table.New(table.Metadata{
	Name:    "messages",
	Columns: []string{"room_id", "id", "sender_id", "sender_device_id", "ciphertext", "plaintext", "reply_to_id", "mentions", "mention_everyone", "mention_roles", "system_type", "system_payload", "attachments", "embeds", "created_at", "updated_at", "deleted_at", "pinned_at", "pinned_by", "thread_id", "webhook_id", "masquerade", "flags", "reference", "snapshot", "interaction", "components"},
	PartKey: []string{"room_id"},
	SortKey: []string{"id"},
})

var attachmentsTable = table.New(table.Metadata{
	Name:    "message_attachments",
	Columns: []string{"room_id", "id", "uploader_id", "message_id", "filename", "content_type", "size", "url", "width", "height", "encrypted", "created_at"},
	PartKey: []string{"room_id"},
	SortKey: []string{"id"},
})

type Repository interface {
	Create(ctx context.Context, m *Message) error
	// Insert stores a message as-is, keeping the timestamps the caller set (used for
	// messages relayed from another instance, which keep their origin created_at).
	Insert(ctx context.Context, m *Message) error
	GetByID(ctx context.Context, roomID, msgID int64) (*Message, error)
	List(ctx context.Context, roomID int64, beforeID *int64, limit int) ([]Message, error)
	// ListSearchRows includes soft-deleted rows so they count against the scan budget.
	ListSearchRows(ctx context.Context, roomID int64, beforeID *int64, limit int) ([]Message, error)
	// ListAfter returns up to limit non-deleted messages immediately after afterID, oldest-first.
	ListAfter(ctx context.Context, roomID, afterID int64, limit int) ([]Message, error)
	// ListOlder returns the oldest non-deleted messages between two ids, neither included.
	ListOlder(ctx context.Context, roomID, afterID, beforeID int64, limit int) ([]Message, error)
	// Update writes an edit: the body column the room uses, and the embeds' stored JSON
	// and the components' unless nil (kept as they are). mentions, unless nil, writes who the
	// message mentions with them, or fails with errEditRaced (edit_mentions.go).
	Update(ctx context.Context, roomID, msgID int64, ciphertext, plaintext string, embeds, components *string, mentions *MentionWrite) (*Message, error)
	// ReplaceEmbeds rewrites the stored embeds only while they are still from, and is not an
	// edit (updated_at stays): the sizes the image proxy learned, written in the background.
	ReplaceEmbeds(ctx context.Context, roomID, msgID int64, from, to string) (bool, error)
	// SoftDelete and RemoveReaction report whether this call removed a live row.
	SoftDelete(ctx context.Context, roomID, msgID int64) (bool, error)

	CreateAttachment(ctx context.Context, a *AttachmentRow) error
	GetAttachment(ctx context.Context, roomID, attachmentID int64) (*AttachmentRow, error)
	// SetAttachmentMessage links an upload to the message that uses it.
	SetAttachmentMessage(ctx context.Context, roomID, attachmentID, msgID int64) error
	DeleteAttachment(ctx context.Context, roomID, attachmentID int64) error

	// WithReactionWrite serializes the distinct emoji check and insert per message.
	WithReactionWrite(ctx context.Context, roomID, messageID int64, write func(context.Context, []Reaction) error) error
	AddReaction(ctx context.Context, roomID, messageID, userID int64, emoji string) error
	RemoveReaction(ctx context.Context, roomID, messageID, userID int64, emoji string) (bool, error)
	ListReactorIDs(ctx context.Context, roomID, messageID int64, emoji string) ([]int64, error)
	ListReactions(ctx context.Context, roomID, messageID int64) ([]Reaction, error)
	// ListReactionsForMessages batches the per-message reads a page of history needs.
	ListReactionsForMessages(ctx context.Context, roomID int64, messageIDs []int64) (map[int64][]Reaction, error)

	// Pins (repo_pins.go): the flag on the message row and room_pins, the room's newest-first
	// list, are written together; GetByIDs reads the pinned rows in one query.
	GetByIDs(ctx context.Context, roomID int64, ids []int64) ([]Message, error)
	// ChangePin returns the pin time and whether this call changed the pin.
	ChangePin(ctx context.Context, roomID, messageID, userID int64, at time.Time, remove bool) (time.Time, bool, error)
	ListPins(ctx context.Context, roomID int64, limit int) ([]Pin, error)
	// SetThreadID points a message at the thread started from it (nil clears it).
	SetThreadID(ctx context.Context, roomID, messageID int64, threadID *int64) error
	// SetFlags writes a message's flags (repo_announce.go).
	SetFlags(ctx context.Context, roomID, msgID int64, flags int) error
	// UpdateWebhookMessage writes an edit made through a webhook: the text, embeds, files and
	// the mentions re-parsed from the new text, with updated_at.
	UpdateWebhookMessage(ctx context.Context, m *Message) error

	// SaveVersion keeps m's text as it stands before an edit, Versions reads what was kept and
	// DropVersions forgets it (edit_history.go).
	SaveVersion(ctx context.Context, m *Message) error
	Versions(ctx context.Context, roomID, msgID int64) ([]Version, error)
	DropVersions(ctx context.Context, roomID, msgID int64) error
}

type repo struct {
	session         gocqlx.Session
	gatewayRecovery bool
	previewRecovery bool
}

// WithRoomPreviewRecovery gates ordinary publication completion on local room repair.
func WithRoomPreviewRecovery() func(*repo) { return func(r *repo) { r.previewRecovery = true } }

// WithGatewayRecovery enables same-row recovery markers in staging. It needs migration 066.
func WithGatewayRecovery() func(*repo) { return func(r *repo) { r.gatewayRecovery = true } }

func NewRepository(session gocqlx.Session, options ...func(*repo)) Repository {
	r := &repo{session: session}
	for _, option := range options {
		option(r)
	}
	return r
}

func (r *repo) Create(ctx context.Context, m *Message) error {
	now := time.Now().UTC()
	m.CreatedAt = now
	m.UpdatedAt = now
	return r.Insert(ctx, m)
}

func (r *repo) Insert(ctx context.Context, m *Message) error {
	if m.CreatedAt.IsZero() {
		m.CreatedAt = time.Now().UTC()
	}
	if m.UpdatedAt.IsZero() {
		m.UpdatedAt = m.CreatedAt
	}
	stmt, names := messagesTable.Insert()
	if r.gatewayRecovery {
		metadata := messagesTable.Metadata()
		metadata.Columns = append(append([]string(nil), metadata.Columns...), "gateway_dirty")
		stmt, names = table.New(metadata).Insert()
	}
	q := r.session.Query(stmt, names).WithContext(ctx)
	if r.gatewayRecovery {
		q.BindStructMap(m, map[string]interface{}{"gateway_dirty": gatewayWriteRevision(ctx)})
	} else {
		q.BindStruct(m)
	}
	if err := q.ExecRelease(); err != nil {
		return err
	}
	if r.gatewayRecovery {
		regionalMutationBarrier("create", m.RoomID, m.ID)
	}
	return nil
}

func (r *repo) GetByID(ctx context.Context, roomID, msgID int64) (*Message, error) {
	var m Message
	stmt, names := messagesTable.Get()
	q := r.session.Query(stmt, names).WithContext(ctx)
	defer q.Release()
	if err := q.Bind(roomID, msgID).Get(&m); err != nil {
		if err == gocql.ErrNotFound {
			return nil, nil
		}
		return nil, err
	}
	return &m, nil
}

func (r *repo) List(ctx context.Context, roomID int64, beforeID *int64, limit int) ([]Message, error) {
	if limit <= 0 || limit > 100 {
		limit = 50
	}
	// Clustering is (id DESC), so a bare partition select already yields newest-first.
	// Push the cursor into the clustering key (id < ?) instead of streaming+discarding
	// every newer row client-side - critical once a room has more than a page of history.
	cols := strings.Join(messagesTable.Metadata().Columns, ", ")
	var q *gocqlx.Queryx
	if beforeID != nil {
		stmt := "SELECT " + cols + " FROM messages WHERE room_id = ? AND id < ?"
		q = r.session.Query(stmt, nil).WithContext(ctx).Bind(roomID, *beforeID)
	} else {
		stmt := "SELECT " + cols + " FROM messages WHERE room_id = ?"
		q = r.session.Query(stmt, nil).WithContext(ctx).Bind(roomID)
	}
	// Small overfetch cushion: soft-deleted rows have no secondary index, so they're
	// still filtered client-side, but the range predicate keeps the scan window tight.
	q = q.PageSize(limit + 20)
	defer q.Release()
	iter := q.Iter()
	defer iter.Close()
	var out []Message
	var row Message
	for iter.StructScan(&row) {
		if row.DeletedAt != nil && !row.DeletedAt.IsZero() {
			continue
		}
		out = append(out, row)
		if len(out) >= limit {
			break
		}
	}
	return out, iter.Close()
}

// ListSearchRows bounds the read in Scylla itself. A normal history read skips
// deletions and could walk the entire partition to fill a single search page.
func (r *repo) ListSearchRows(ctx context.Context, roomID int64, beforeID *int64, limit int) ([]Message, error) {
	stmt := "SELECT " + strings.Join(messagesTable.Metadata().Columns, ", ") + " FROM messages WHERE room_id = ?"
	args := []any{roomID}
	if beforeID != nil {
		stmt += " AND id < ?"
		args = append(args, *beforeID)
	}
	var rows []Message
	err := r.session.Query(stmt+" LIMIT ?", nil).WithContext(ctx).Bind(append(args, limit)...).SelectRelease(&rows)
	return rows, err
}

// ListAfter returns up to limit non-deleted messages immediately AFTER afterID, oldest-first
// (ascending id): the rows *closest* to the cursor, not the newest in the room - what "load
// newer" from a jumped-to window needs.
//
// It never asks Scylla for ascending order. The table is clustered id DESC, and a reversed
// read (ORDER BY id ASC) on Scylla 2025.4 can miss rows for several seconds after an
// early-stopping cursor read such as the one deleting a room's newest message does, while
// reads in the table's own order stay right. So it reads natively over a window of ids past
// the cursor, reverses that in memory, and moves the window on: it starts at about a minute
// of snowflake ids, widens fourfold while windows come back sparse (a quiet room or an old
// cursor costs a handful of empty reads), and narrows when one window holds more rows than
// a read should carry.
func (r *repo) ListAfter(ctx context.Context, roomID, afterID int64, limit int) ([]Message, error) {
	if limit <= 0 || limit > 100 {
		limit = 50
	}
	newest, ok, err := r.newestID(ctx, roomID)
	if err != nil || !ok || newest <= afterID {
		return nil, err
	}
	return r.listBetween(ctx, roomID, afterID, newest, limit)
}

// ListOlder reads what the retention job deletes (retention.go).
func (r *repo) ListOlder(ctx context.Context, roomID, afterID, beforeID int64, limit int) ([]Message, error) {
	return r.listBetween(ctx, roomID, afterID, beforeID-1, limit)
}

// listBetween reads the oldest live messages with afterID < id <= newest.
func (r *repo) listBetween(ctx context.Context, roomID, afterID, newest int64, limit int) ([]Message, error) {
	var out []Message
	lo, span := afterID, afterFirstSpan
	for lo < newest && len(out) < limit {
		hi := newest
		if span < newest-lo {
			hi = lo + span
		}
		rows, full, err := r.window(ctx, roomID, lo, hi, afterWindowRows)
		if err != nil {
			return nil, err
		}
		if full && hi-lo > 1 {
			// More rows than one read should carry: read a narrower window instead.
			span = max((hi-lo)/8, 1)
			continue
		}
		for i := len(rows) - 1; i >= 0 && len(out) < limit; i-- { // rows are newest-first
			if rows[i].DeletedAt == nil || rows[i].DeletedAt.IsZero() {
				out = append(out, rows[i])
			}
		}
		lo = hi
		if len(rows) < afterWindowRows/4 && span <= math.MaxInt64/4 {
			span *= 4
		}
	}
	return out, nil
}

const (
	// afterFirstSpan is ListAfter's first window: about a minute of snowflake ids
	// (milliseconds above bit 22).
	afterFirstSpan int64 = 60_000 << 22
	// afterWindowRows is the most rows one ListAfter window read carries.
	afterWindowRows = 250
)

// newestID is the room's newest message id, deleted or not.
func (r *repo) newestID(ctx context.Context, roomID int64) (int64, bool, error) {
	var newest int64
	err := r.session.Session.Query("SELECT id FROM messages WHERE room_id = ? LIMIT 1", roomID).WithContext(ctx).Scan(&newest)
	if errors.Is(err, gocql.ErrNotFound) {
		return 0, false, nil
	}
	return newest, err == nil, err
}

// window reads the messages with lo < id <= hi in the table's own order (newest first). full
// says there were more than most; rows then holds only the newest most of them.
func (r *repo) window(ctx context.Context, roomID, lo, hi int64, most int) ([]Message, bool, error) {
	cols := strings.Join(messagesTable.Metadata().Columns, ", ")
	stmt := "SELECT " + cols + " FROM messages WHERE room_id = ? AND id > ? AND id <= ? LIMIT ?"
	var rows []Message
	if err := r.session.Query(stmt, nil).WithContext(ctx).Bind(roomID, lo, hi, most+1).SelectRelease(&rows); err != nil {
		return nil, false, err
	}
	if len(rows) > most {
		return rows[:most], true, nil
	}
	return rows, false, nil
}

// updateLive serializes edits with the content scrub. Only the delete that
// wins this condition may roll back mentions, thread counts and other effects.
// Requiring a sender also prevents an update from creating an absent row.
func (r *repo) updateLive(ctx context.Context, cols []string, values ...any) (bool, error) {
	return r.updateLiveIf(ctx, cols, "", values...)
}

// updateLiveIf is updateLive with more conditions, whose values follow the row's key.
func (r *repo) updateLiveIf(ctx context.Context, cols []string, conditions string, values ...any) (bool, error) {
	stmt, _ := messagesTable.Update(cols...)
	return r.session.Session.Query(stmt+" IF deleted_at = null AND sender_id != null"+conditions, values...).WithContext(ctx).MapScanCAS(map[string]any{})
}

// Update writes exactly one of ciphertext/plaintext (the other passed as ""), matching
// whichever the room's E2EE setting dictates. Previously this always wrote `ciphertext`
// regardless of the room's setting, so editing was effectively broken for plaintext rooms.
// embeds and components, when not nil, are their new stored JSON ("" clears them); an edit of
// those alone passes both bodies empty and leaves the text as it is.
func (r *repo) Update(ctx context.Context, roomID, msgID int64, ciphertext, plaintext string, embeds, components *string, mentions *MentionWrite) (*Message, error) {
	m, err := r.GetByID(ctx, roomID, msgID)
	if err != nil || m == nil {
		return m, err
	}
	if m.DeletedAt != nil && !m.DeletedAt.IsZero() {
		return nil, nil
	}
	now := time.Now().UTC()
	var cols []string
	var values []interface{}
	switch {
	case plaintext != "":
		cols, values = append(cols, "plaintext"), append(values, plaintext)
	case ciphertext != "" || (embeds == nil && components == nil):
		cols, values = append(cols, "ciphertext"), append(values, ciphertext)
	}
	if embeds != nil {
		cols, values = append(cols, "embeds"), append(values, *embeds)
	}
	if components != nil {
		cols, values = append(cols, "components"), append(values, *components)
	}
	conditions, expected := "", []interface{}(nil)
	if mentions != nil {
		from := mentions.From
		if !m.UpdatedAt.Equal(from.UpdatedAt) || m.Flags != from.Flags {
			return nil, errEditRaced
		}
		if !now.Truncate(time.Millisecond).After(from.UpdatedAt) {
			now = from.UpdatedAt.Add(time.Millisecond) // every edit is told apart by its time
		}
		conditions, expected = " AND updated_at = ?", []interface{}{timeOrNull(from.UpdatedAt)}
		flags := m.Flags
		m.setMentioned(mentions.To)
		cols = append(cols, "mentions", "mention_roles", "mention_everyone")
		values = append(values, m.Mentions, m.MentionRoles, m.MentionEveryone)
		if m.Flags != flags {
			cols, values = append(cols, "flags"), append(values, m.Flags)
			conditions, expected = conditions+" AND flags = ?", append(expected, flags)
		}
	}
	cols = append(cols, "updated_at")
	values = append(values, now)
	if r.gatewayRecovery {
		cols = append(cols, "gateway_dirty")
		values = append(values, gatewayWriteRevision(ctx))
	}
	values = append(append(values, roomID, msgID), expected...)
	applied, err := r.updateLiveIf(ctx, cols, conditions, values...)
	if last := len(values) - 1; err == nil && !applied && len(expected) == 2 && values[last] == 0 {
		values[last] = nil // a message from before flags has none, which reads as 0
		applied, err = r.updateLiveIf(ctx, cols, conditions, values...)
	}
	if err != nil {
		return nil, err
	}
	if !applied {
		if mentions != nil {
			return nil, errEditRaced // or deleted, which reading it again tells
		}
		return nil, nil
	}
	if r.gatewayRecovery {
		regionalMutationBarrier("edit", roomID, msgID)
	}
	switch {
	case plaintext != "":
		m.Plaintext = plaintext
	case ciphertext != "" || (embeds == nil && components == nil):
		m.Ciphertext = ciphertext
		m.Plaintext = plaintext
	}
	if embeds != nil {
		m.EmbedsJSON = *embeds
	}
	if components != nil {
		m.ComponentsJSON = *components
	}
	m.UpdatedAt = now
	return m, nil
}

// ReplaceEmbeds is a lightweight transaction, so an edit (or a delete, which scrubs the
// column) that landed while the images were being fetched is never undone.
func (r *repo) ReplaceEmbeds(ctx context.Context, roomID, msgID int64, from, to string) (bool, error) {
	// MapScanCAS: with no destinations, ScanCAS fails after a write that applied.
	return r.session.Session.
		Query("UPDATE messages SET embeds = ? WHERE room_id = ? AND id = ? IF embeds = ?", to, roomID, msgID, from).
		WithContext(ctx).
		MapScanCAS(map[string]interface{}{})
}

// SoftDelete marks a message deleted AND scrubs its content columns - previously only
// `deleted_at` was set, so "deleted" messages (including full plaintext content in
// non-E2EE rooms) remained fully recoverable from Scylla indefinitely.
func (r *repo) SoftDelete(ctx context.Context, roomID, msgID int64) (bool, error) {
	now := time.Now().UTC()
	cols := []string{"deleted_at", "pinned_at", "pinned_by", "ciphertext", "plaintext", "mentions", "mention_everyone", "mention_roles", "attachments", "embeds", "snapshot", "interaction", "components"}
	values := []interface{}{now, nil, nil, "", "", nil, false, nil, "", "", "", "", ""}
	if r.gatewayRecovery {
		cols = append(cols, "gateway_dirty")
		values = append(values, gatewayWriteRevision(ctx))
	}
	values = append(values, roomID, msgID)
	applied, err := r.updateLive(ctx, cols, values...)
	if err != nil || !applied {
		return false, err
	}
	if r.gatewayRecovery {
		regionalMutationBarrier("delete", roomID, msgID)
	}
	return true, nil
}

func (r *repo) CreateAttachment(ctx context.Context, a *AttachmentRow) error {
	if a.CreatedAt.IsZero() {
		a.CreatedAt = time.Now().UTC()
	}
	stmt, names := attachmentsTable.Insert()
	q := r.session.Query(stmt, names).WithContext(ctx)
	return q.BindStruct(a).ExecRelease()
}

func (r *repo) GetAttachment(ctx context.Context, roomID, attachmentID int64) (*AttachmentRow, error) {
	var a AttachmentRow
	stmt, names := attachmentsTable.Get()
	q := r.session.Query(stmt, names).WithContext(ctx)
	defer q.Release()
	if err := q.Bind(roomID, attachmentID).Get(&a); err != nil {
		if err == gocql.ErrNotFound {
			return nil, nil
		}
		return nil, err
	}
	return &a, nil
}

func (r *repo) SetAttachmentMessage(ctx context.Context, roomID, attachmentID, msgID int64) error {
	stmt, names := attachmentsTable.Update("message_id")
	q := r.session.Query(stmt, names).WithContext(ctx)
	return q.Bind(msgID, roomID, attachmentID).ExecRelease()
}

func (r *repo) DeleteAttachment(ctx context.Context, roomID, attachmentID int64) error {
	stmt, names := attachmentsTable.Delete()
	q := r.session.Query(stmt, names).WithContext(ctx)
	return q.Bind(roomID, attachmentID).ExecRelease()
}

func (r *repo) UpdateWebhookMessage(ctx context.Context, m *Message) error {
	m.UpdatedAt = time.Now().UTC()
	applied, err := r.updateLive(ctx, []string{"plaintext", "embeds", "attachments", "mentions", "mention_everyone", "mention_roles", "updated_at"},
		m.Plaintext, m.EmbedsJSON, m.AttachmentsJSON, m.Mentions, m.MentionEveryone, m.MentionRoles, m.UpdatedAt, m.RoomID, m.ID)
	if err == nil && !applied {
		return ErrMessageNotFound
	}
	return err
}

func timeOrNull(t time.Time) any {
	if t.IsZero() {
		return nil
	}
	return t
}
