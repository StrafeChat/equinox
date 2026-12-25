package spaces

import (
	"context"
	"fmt"

	"github.com/StrafeChat/equinox/internal/cluster"
	"github.com/gocql/gocql"

	"github.com/scylladb/gocqlx/v3/table"
)

var spaceMemberNotesTable = table.New(table.Metadata{
	Name:    "space_member_notes",
	Columns: []string{"space_id", "user_id", "id", "author_id", "note", "created_at"},
	PartKey: []string{"space_id"},
	SortKey: []string{"user_id", "id"},
})

// noteRepository is the notes part of the Repository.
type noteRepository interface {
	// ListMemberNotes is the notes on one person, oldest first.
	ListMemberNotes(ctx context.Context, spaceID, userID int64) ([]MemberNote, error)
	// InsertMemberNote enforces the per-person limit within this space.
	InsertMemberNote(ctx context.Context, n *MemberNote) error
	DeleteMemberNote(ctx context.Context, spaceID, userID, noteID int64) error
	CountMemberNotes(ctx context.Context, spaceID int64) (map[int64]int, error)
	// DeleteNotesOnUser and DeleteNotesInSpace wipe an account's and a space's notes.
	DeleteNotesOnUser(ctx context.Context, userID int64) error
	DeleteNotesInSpace(ctx context.Context, spaceID int64) error
}

func (r *repo) exec(ctx context.Context, cql string, args ...interface{}) error {
	return r.session.Query(cql, nil).WithContext(ctx).Bind(args...).ExecRelease()
}

func (r *repo) ListMemberNotes(ctx context.Context, spaceID, userID int64) ([]MemberNote, error) {
	var out []MemberNote
	err := r.session.Query("SELECT space_id, user_id, id, author_id, note, created_at FROM space_member_notes WHERE space_id = ? AND user_id = ?", nil).
		WithContext(ctx).Bind(spaceID, userID).SelectRelease(&out)
	return out, err
}

func (r *repo) InsertMemberNote(ctx context.Context, n *MemberNote) error {
	ctx, release, err := cluster.BeginListWrite(ctx, r.session, fmt.Sprintf("member-notes:%d:%d", n.SpaceID, n.UserID))
	if err != nil {
		return err
	}
	defer release()
	var count int
	if err := r.session.Session.Query("SELECT count(*) FROM space_member_notes WHERE space_id = ? AND user_id = ?", n.SpaceID, n.UserID).
		WithContext(ctx).Consistency(gocql.Quorum).Scan(&count); err != nil {
		return err
	}
	if count >= MaxMemberNotes {
		return ErrTooManyMemberNotes
	}
	// The lookup row first: a note it does not name would survive the account's deletion.
	if err := r.exec(ctx, "INSERT INTO space_member_notes_by_user (user_id, space_id) VALUES (?, ?)", n.UserID, n.SpaceID); err != nil {
		return err
	}
	stmt, names := spaceMemberNotesTable.Insert()
	q := r.session.Query(stmt, names).WithContext(ctx).BindStruct(n)
	q.SetConsistency(gocql.Quorum)
	return q.ExecRelease()
}

func (r *repo) DeleteMemberNote(ctx context.Context, spaceID, userID, noteID int64) error {
	return r.exec(ctx, "DELETE FROM space_member_notes WHERE space_id = ? AND user_id = ? AND id = ?", spaceID, userID, noteID)
}

func (r *repo) CountMemberNotes(ctx context.Context, spaceID int64) (map[int64]int, error) {
	q := r.session.Query("SELECT user_id, COUNT(*) FROM space_member_notes WHERE space_id = ? GROUP BY user_id", nil).WithContext(ctx).Bind(spaceID)
	defer q.Release()
	iter := q.Iter()
	out := map[int64]int{}
	var userID, n int64
	for iter.Scan(&userID, &n) {
		out[userID] = int(n)
	}
	return out, iter.Close()
}

func (r *repo) DeleteNotesOnUser(ctx context.Context, userID int64) error {
	var spaceIDs []int64
	if err := r.session.Query("SELECT space_id FROM space_member_notes_by_user WHERE user_id = ?", nil).WithContext(ctx).Bind(userID).SelectRelease(&spaceIDs); err != nil {
		return err
	}
	for _, sid := range spaceIDs {
		if err := r.exec(ctx, "DELETE FROM space_member_notes WHERE space_id = ? AND user_id = ?", sid, userID); err != nil {
			return err
		}
	}
	if len(spaceIDs) == 0 {
		return nil
	}
	return r.exec(ctx, "DELETE FROM space_member_notes_by_user WHERE user_id = ?", userID)
}

func (r *repo) DeleteNotesInSpace(ctx context.Context, spaceID int64) error {
	counts, err := r.CountMemberNotes(ctx, spaceID)
	if err != nil {
		return err
	}
	for userID := range counts {
		if err := r.exec(ctx, "DELETE FROM space_member_notes_by_user WHERE user_id = ? AND space_id = ?", userID, spaceID); err != nil {
			return err
		}
	}
	return r.exec(ctx, "DELETE FROM space_member_notes WHERE space_id = ?", spaceID)
}
