package spaces

import (
	"context"
	"errors"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/StrafeChat/equinox/internal/id"
	"github.com/StrafeChat/equinox/internal/modules/auth"
	"github.com/StrafeChat/equinox/internal/modules/permissions"
)

// Moderator notes: private context on a person, shared by a space's moderators and kept when
// the person leaves or is banned. Whoever holds Kick Members or Ban Members reads and writes
// them, but only on people they could act on: never on themself, someone ranked level with or
// above them, or the owner, so nobody learns what is written about them. Notes are not
// edited, only added and deleted, and both are audit-logged without the text, because the
// audit log has other readers (Manage Space). No event announces them.

const (
	MaxMemberNoteRunes = 1000
	// MaxMemberNotes caps the notes on one person in one space.
	MaxMemberNotes = 100
)

var (
	ErrInvalidMemberNote  = errors.New("a note needs between 1 and 1000 characters")
	ErrTooManyMemberNotes = errors.New("this person already has the maximum of 100 notes")
	ErrMemberNoteNotFound = errors.New("note not found")
	ErrNotNoteAuthor      = errors.New("only the note's author or someone with Manage Space can delete it")
)

// MemberNote maps to space_member_notes.
type MemberNote struct {
	SpaceID   int64     `db:"space_id"`
	UserID    int64     `db:"user_id"`
	ID        int64     `db:"id"`
	AuthorID  int64     `db:"author_id"`
	Text      string    `db:"note"`
	CreatedAt time.Time `db:"created_at"`

	// Deletable is whether the person asking may delete it.
	Deletable bool `db:"-"`
}

// noteFederator is the notes half of the Federator: a mirror's moderator asking the origin,
// which makes every check. Notes are never stored on a mirror.
type noteFederator interface {
	RemoteListNotes(ctx context.Context, origin string, spaceID int64, user *auth.User, targetID int64) ([]MemberNote, map[int64]*auth.User, error)
	RemoteAddNote(ctx context.Context, origin string, spaceID int64, user *auth.User, targetID int64, text string) (*MemberNote, error)
	RemoteDeleteNote(ctx context.Context, origin string, spaceID int64, user *auth.User, targetID, noteID int64) error
	RemoteNoteCounts(ctx context.Context, origin string, spaceID int64, user *auth.User) (map[int64]int, error)
}

func cleanMemberNote(text string) (string, error) {
	text = strings.TrimSpace(strings.ToValidUTF8(text, ""))
	if n := utf8.RuneCountInString(text); n == 0 || n > MaxMemberNoteRunes {
		return "", ErrInvalidMemberNote
	}
	return text, nil
}

func canKeepNotes(base int64) bool {
	return base&(permissions.PermKickMembers|permissions.PermBanMembers|permissions.PermAdministrator) != 0
}

// assertNotesOn allows actorID the notes on targetID in a space hosted here.
func (s *Service) assertNotesOn(ctx context.Context, actorID, spaceID, targetID int64) error {
	sp, err := s.repo.GetByID(ctx, spaceID)
	if err != nil {
		return err
	}
	if sp == nil {
		return ErrSpaceNotFound
	}
	base, err := s.SpacePermissionBase(ctx, actorID, spaceID)
	if err != nil {
		return err
	}
	if !canKeepNotes(base) {
		return ErrMissingPerm
	}
	if targetID == sp.OwnerID {
		return ErrCannotModerateOwner
	}
	if actorID == sp.OwnerID {
		return nil
	}
	targetRoles, isMember, err := s.repo.MemberRoleIDs(ctx, spaceID, targetID)
	if err != nil {
		return err
	}
	if !isMember {
		return nil // left, kicked or banned: no rank to respect
	}
	everyoneID, byID, actorHighest, err := s.memberRoleContext(ctx, spaceID, actorID)
	if err != nil {
		return err
	}
	if highestRolePosition(targetRoles, everyoneID, byID) >= actorHighest {
		return ErrRoleHierarchy
	}
	return nil
}

// ListMemberNotes returns the notes on a person, oldest first, and their authors.
func (s *Service) ListMemberNotes(ctx context.Context, actorID, spaceID, targetID int64) ([]MemberNote, map[int64]*auth.User, error) {
	if origin, actor, err := s.remoteSpace(ctx, actorID, spaceID); err != nil {
		return nil, nil, err
	} else if origin != "" {
		return s.fed.RemoteListNotes(ctx, origin, spaceID, actor, targetID)
	}
	if err := s.assertNotesOn(ctx, actorID, spaceID, targetID); err != nil {
		return nil, nil, err
	}
	notes, err := s.repo.ListMemberNotes(ctx, spaceID, targetID)
	if err != nil {
		return nil, nil, err
	}
	base, err := s.SpacePermissionBase(ctx, actorID, spaceID)
	if err != nil {
		return nil, nil, err
	}
	manages := permissions.Has(base, permissions.PermManageSpace)
	seen, ids := map[int64]bool{}, []int64{}
	for i := range notes {
		notes[i].Deletable = manages || notes[i].AuthorID == actorID
		if a := notes[i].AuthorID; !seen[a] {
			seen[a] = true
			ids = append(ids, a)
		}
	}
	authors := map[int64]*auth.User{}
	if len(ids) > 0 {
		list, err := s.userRepo.GetByIDs(ctx, ids)
		if err != nil {
			return nil, nil, err
		}
		for _, u := range list {
			if u != nil {
				authors[u.ID] = u
			}
		}
	}
	return notes, authors, nil
}

// AddMemberNote writes a note on a person, who need not be a member any more.
func (s *Service) AddMemberNote(ctx context.Context, actorID, spaceID, targetID int64, text string) (*MemberNote, error) {
	text, err := cleanMemberNote(text)
	if err != nil {
		return nil, err
	}
	if origin, actor, err := s.remoteSpace(ctx, actorID, spaceID); err != nil {
		return nil, err
	} else if origin != "" {
		return s.fed.RemoteAddNote(ctx, origin, spaceID, actor, targetID, text)
	}
	if err := s.assertNotesOn(ctx, actorID, spaceID, targetID); err != nil {
		return nil, err
	}
	target, err := s.userRepo.GetByID(ctx, targetID)
	if err != nil {
		return nil, err
	}
	if target == nil || target.IsDeleted() {
		return nil, ErrMemberNotFound
	}
	existing, err := s.repo.ListMemberNotes(ctx, spaceID, targetID)
	if err != nil {
		return nil, err
	}
	if len(existing) >= MaxMemberNotes {
		return nil, ErrTooManyMemberNotes
	}
	n := &MemberNote{SpaceID: spaceID, UserID: targetID, ID: id.Next(), AuthorID: actorID, Text: text, CreatedAt: time.Now().UTC(), Deletable: true}
	if err := s.repo.InsertMemberNote(ctx, n); err != nil {
		return nil, err
	}
	s.audit(ctx, spaceID, actorID, AuditMemberNoteAdd, id.Format(targetID), nil, "")
	return n, nil
}

// DeleteMemberNote removes a note: its author's own, or anyone's with Manage Space.
func (s *Service) DeleteMemberNote(ctx context.Context, actorID, spaceID, targetID, noteID int64) error {
	if origin, actor, err := s.remoteSpace(ctx, actorID, spaceID); err != nil {
		return err
	} else if origin != "" {
		return s.fed.RemoteDeleteNote(ctx, origin, spaceID, actor, targetID, noteID)
	}
	notes, _, err := s.ListMemberNotes(ctx, actorID, spaceID, targetID)
	if err != nil {
		return err
	}
	for _, n := range notes {
		if n.ID != noteID {
			continue
		}
		if !n.Deletable {
			return ErrNotNoteAuthor
		}
		if err := s.repo.DeleteMemberNote(ctx, spaceID, targetID, noteID); err != nil {
			return err
		}
		s.audit(ctx, spaceID, actorID, AuditMemberNoteDelete, id.Format(targetID), nil, "")
		return nil
	}
	return ErrMemberNoteNotFound
}

// MemberNoteCounts is how many notes each person has, leaving out those whose notes actorID
// may not read.
func (s *Service) MemberNoteCounts(ctx context.Context, actorID, spaceID int64) (map[int64]int, error) {
	if origin, actor, err := s.remoteSpace(ctx, actorID, spaceID); err != nil {
		return nil, err
	} else if origin != "" {
		return s.fed.RemoteNoteCounts(ctx, origin, spaceID, actor)
	}
	base, err := s.SpacePermissionBase(ctx, actorID, spaceID)
	if err != nil {
		return nil, err
	}
	if !canKeepNotes(base) {
		return nil, ErrMissingPerm
	}
	counts, err := s.repo.CountMemberNotes(ctx, spaceID)
	if err != nil || len(counts) == 0 {
		return counts, err
	}
	sp, everyoneID, byID, actorHighest, err := s.roleContext(ctx, spaceID, actorID)
	if err != nil {
		return nil, err
	}
	delete(counts, sp.OwnerID)
	if actorID == sp.OwnerID {
		return counts, nil
	}
	members, err := s.repo.ListMembers(ctx, spaceID)
	if err != nil {
		return nil, err
	}
	for _, m := range members {
		if highestRolePosition(m.RoleIDs, everyoneID, byID) >= actorHighest {
			delete(counts, m.UserID)
		}
	}
	return counts, nil
}

// PurgeAccountNotes deletes every note on an account, in the spaces hosted here it is or was
// in: part of deleting the account, whether it lived here or on another instance.
func (s *Service) PurgeAccountNotes(ctx context.Context, userID int64) error {
	return s.repo.DeleteNotesOnUser(ctx, userID)
}
