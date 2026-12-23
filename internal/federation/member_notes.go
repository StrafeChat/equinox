package federation

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/StrafeChat/equinox/internal/id"
	"github.com/StrafeChat/equinox/internal/modules/auth"
	"github.com/StrafeChat/equinox/internal/modules/spaces"
)

// Moderator notes for a mirror's moderators: note.* operations of /spaces/manage. The origin
// keeps the notes and makes every check; the mirror passes them on and stores nothing.

type manageNoteParams struct {
	User string `json:"user"` // FID of the person the note is on
	ID   string `json:"id,omitempty"`
	Text string `json:"text,omitempty"`
}

type manageNote struct {
	ID        string    `json:"id"`
	Author    *Profile  `json:"author,omitempty"`
	Text      string    `json:"text"`
	CreatedAt time.Time `json:"created_at"`
	Deletable bool      `json:"deletable"`
}

type manageNotes struct {
	Notes []manageNote `json:"notes"`
}

type manageNoteCounts struct {
	Counts map[string]int `json:"counts"` // by FID
}

// runNoteOp is runSpaceOp for note.*, at the origin.
func (s *Service) runNoteOp(ctx context.Context, op string, actor *auth.User, spaceID int64, params json.RawMessage) (any, error) {
	if op == "note.counts" {
		counts, err := s.spaceSvc.MemberNoteCounts(ctx, actor.ID, spaceID)
		if err != nil {
			return nil, err
		}
		ids := make([]int64, 0, len(counts))
		for uid := range counts {
			ids = append(ids, uid)
		}
		out := manageNoteCounts{Counts: map[string]int{}}
		if len(ids) == 0 {
			return out, nil
		}
		people, err := s.users.GetByIDs(ctx, ids)
		if err != nil {
			return nil, err
		}
		for _, u := range people {
			if u != nil {
				out.Counts[s.FIDOf(u)] = counts[u.ID]
			}
		}
		return out, nil
	}
	var p manageNoteParams
	if err := decodeParams(params, &p); err != nil {
		return nil, err
	}
	target, err := s.ResolveLocalID(ctx, p.User)
	if err != nil {
		return nil, err
	}
	switch op {
	case "note.list":
		notes, authors, err := s.spaceSvc.ListMemberNotes(ctx, actor.ID, spaceID, target)
		if err != nil {
			return nil, err
		}
		out := manageNotes{Notes: make([]manageNote, 0, len(notes))}
		for i := range notes {
			out.Notes = append(out.Notes, s.noteWire(&notes[i], authors[notes[i].AuthorID]))
		}
		return out, nil
	case "note.add":
		n, err := s.spaceSvc.AddMemberNote(ctx, actor.ID, spaceID, target, p.Text)
		if err != nil {
			return nil, err
		}
		return s.noteWire(n, actor), nil
	case "note.delete":
		noteID, err := id.Parse(p.ID)
		if err != nil {
			return nil, errBadParams
		}
		return nil, s.spaceSvc.DeleteMemberNote(ctx, actor.ID, spaceID, target, noteID)
	}
	return nil, errUnknownAction
}

func (s *Service) noteWire(n *spaces.MemberNote, author *auth.User) manageNote {
	w := manageNote{ID: id.Format(n.ID), Text: n.Text, CreatedAt: n.CreatedAt, Deletable: n.Deletable}
	if author != nil {
		p := s.ProfileOf(author)
		w.Author = &p
	}
	return w
}

// askNotes runs a note.* operation at the origin; targetID 0 names nobody.
func (s *Service) askNotes(ctx context.Context, origin string, spaceID int64, user *auth.User, op string, targetID int64, p manageNoteParams, result any) error {
	if targetID != 0 {
		fid, err := s.fidOfLocal(ctx, targetID)
		if err != nil {
			return err
		}
		p.User = fid
	}
	err := s.manage(ctx, origin, spaceID, user, op, p, result)
	if isUnknownAction(err) {
		return fmt.Errorf("%w: %s at %s", spaces.ErrOriginLacksOperation, op, origin)
	}
	return err
}

func noteFromWire(w manageNote, spaceID, targetID int64) (*spaces.MemberNote, error) {
	noteID, err := id.Parse(w.ID)
	if err != nil {
		return nil, spaces.ErrOriginUnavailable
	}
	return &spaces.MemberNote{SpaceID: spaceID, UserID: targetID, ID: noteID, Text: clampText(w.Text, spaces.MaxMemberNoteRunes), CreatedAt: w.CreatedAt, Deletable: w.Deletable}, nil
}

func (s *Service) RemoteListNotes(ctx context.Context, origin string, spaceID int64, user *auth.User, targetID int64) ([]spaces.MemberNote, map[int64]*auth.User, error) {
	var res manageNotes
	if err := s.askNotes(ctx, origin, spaceID, user, "note.list", targetID, manageNoteParams{}, &res); err != nil {
		return nil, nil, err
	}
	notes, authors := make([]spaces.MemberNote, 0, len(res.Notes)), map[int64]*auth.User{}
	for _, w := range res.Notes {
		n, err := noteFromWire(w, spaceID, targetID)
		if err != nil {
			return nil, nil, err
		}
		if w.Author != nil {
			if u, err := s.resolveProfile(ctx, *w.Author, origin); err == nil {
				authors[u.ID] = u
				n.AuthorID = u.ID
			}
		}
		notes = append(notes, *n)
	}
	return notes, authors, nil
}

func (s *Service) RemoteAddNote(ctx context.Context, origin string, spaceID int64, user *auth.User, targetID int64, text string) (*spaces.MemberNote, error) {
	var res manageNote
	if err := s.askNotes(ctx, origin, spaceID, user, "note.add", targetID, manageNoteParams{Text: text}, &res); err != nil {
		return nil, err
	}
	n, err := noteFromWire(res, spaceID, targetID)
	if err != nil {
		return nil, err
	}
	n.AuthorID = user.ID
	return n, nil
}

func (s *Service) RemoteDeleteNote(ctx context.Context, origin string, spaceID int64, user *auth.User, targetID, noteID int64) error {
	return s.askNotes(ctx, origin, spaceID, user, "note.delete", targetID, manageNoteParams{ID: id.Format(noteID)}, nil)
}

func (s *Service) RemoteNoteCounts(ctx context.Context, origin string, spaceID int64, user *auth.User) (map[int64]int, error) {
	var res manageNoteCounts
	if err := s.askNotes(ctx, origin, spaceID, user, "note.counts", 0, manageNoteParams{}, &res); err != nil {
		return nil, err
	}
	out := make(map[int64]int, len(res.Counts))
	for fid, n := range res.Counts {
		// Someone this instance has never seen is not in any list it shows.
		if uid, err := s.ResolveLocalID(ctx, fid); err == nil {
			out[uid] = n
		}
	}
	return out, nil
}
