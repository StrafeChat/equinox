package export

import (
	"archive/zip"
	"compress/flate"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io"
	"os"
	"path"
	"strings"
	"time"
	"unicode"

	"github.com/StrafeChat/equinox/internal/id"
	"github.com/StrafeChat/equinox/internal/logger"
	"github.com/StrafeChat/equinox/internal/modules/auth"
	"github.com/StrafeChat/equinox/internal/modules/messages"
)

// Format and Version name the archive's layout for whatever reads one. The version changes
// when a file or field that was there is renamed, removed or means something else.
const (
	Format  = "strafechat.account-export"
	Version = 1

	// flushEvery is how often what is written so far is pushed out to the reader, so that a
	// proxy does not take a long run of rooms with nothing in them for a dead connection.
	flushEvery = 10 * time.Second
)

// Contents is one file of the archive, as the index and export.json list it.
type Contents struct {
	Path  string `json:"path"`
	Title string `json:"title"`
	About string `json:"about"`
	Items int    `json:"items"`
}

type manifest struct {
	Format     string     `json:"format"`
	Version    int        `json:"version"`
	Instance   string     `json:"instance"`
	Account    string     `json:"account_id"`
	Username   string     `json:"username"`
	CreatedAt  time.Time  `json:"created_at"`
	Contents   []Contents `json:"contents"`
	Encrypted  int        `json:"encrypted_messages_not_included"`
	NotHere    []string   `json:"not_included"`
	Incomplete []string   `json:"incomplete"`
}

var notHere = []string{
	"Secrets: your password, two-factor and recovery codes, passkeys, session tokens, bot tokens and encryption keys.",
	"The text of end-to-end encrypted messages, which the server cannot read. A signed-in device can: in StrafeChat, open Settings, Security, and save your encrypted messages.",
	"Reactions you added to messages.",
	"What other people wrote to you, and messages of yours in group PMs you have left.",
	"Notes that a space's moderators or this instance's administrators keep, and reports you sent. Ask them.",
	"Copies other instances hold of what you posted in spaces shared with them.",
	"The rooms, roles and emoji of spaces you own, which belong to the space.",
}

//go:embed index.html
var indexHTML string

var indexTemplate = template.Must(template.New("index").Parse(indexHTML))

// archive is one zip being written.
type archive struct {
	zip   *zip.Writer
	flate *flate.Writer // the open entry's compressor
	flush func() error  // hands what the zip wrote to the reader
	last  time.Time
}

func newArchive(w io.Writer, flush func() error) *archive {
	a := &archive{zip: zip.NewWriter(w), flush: flush, last: time.Now()}
	a.zip.RegisterCompressor(zip.Deflate, func(w io.Writer) (io.WriteCloser, error) {
		f, err := flate.NewWriter(w, flate.DefaultCompression)
		a.flate = f
		return f, err
	})
	return a
}

// breathe sends what there is every flushEvery. An empty compressor still flushes a few bytes.
func (a *archive) breathe() error {
	if time.Since(a.last) < flushEvery {
		return nil
	}
	a.last = time.Now()
	if a.flate != nil {
		if err := a.flate.Flush(); err != nil {
			return err
		}
	}
	if err := a.zip.Flush(); err != nil {
		return err
	}
	return a.flush()
}

func (a *archive) create(name string, method uint16, at time.Time) (io.Writer, error) {
	a.flate = nil
	return a.zip.CreateHeader(&zip.FileHeader{Name: name, Method: method, Modified: at})
}

func (a *archive) json(name string, at time.Time, v any) error {
	w, err := a.create(name, zip.Deflate, at)
	if err != nil {
		return err
	}
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	enc.SetEscapeHTML(false)
	return enc.Encode(v)
}

// Write builds the archive into w. Something that cannot be read is named in the index and
// skipped, since the rest is still worth having; only a reader that went away stops it.
func (s *Service) Write(ctx context.Context, w io.Writer, flush func() error, instance string, u *auth.User, files bool) error {
	now := s.now().UTC().Truncate(time.Second)
	a := newArchive(w, flush)
	m := manifest{Format: Format, Version: Version, Instance: instance, Account: id.Format(u.ID), Username: u.Username,
		CreatedAt: now, NotHere: notHere, Incomplete: []string{}}
	failed := func(what string, err error) {
		logger.Err("export", err, map[string]any{"stage": what, "user_id": u.ID})
		m.Incomplete = append(m.Incomplete, what)
	}

	places, err := s.places(ctx, u)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil {
		failed("The list of your rooms could not be read, so rooms.json and messages.json are missing rooms.", err)
	}
	for _, sec := range s.sections() {
		data, n, err := sec.read(ctx, u, places)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil {
			failed(sec.path+" could not be read and is not here.", err)
			continue
		}
		if err := a.json(sec.path, now, data); err != nil {
			return err
		}
		m.Contents = append(m.Contents, Contents{sec.path, sec.title, sec.about, n})
		if err := a.breathe(); err != nil {
			return err
		}
	}

	var uploads []*upload
	count, encrypted, unread, err := s.messages(ctx, a, now, u, places, files, &uploads)
	if err != nil {
		return err
	}
	m.Encrypted = encrypted
	m.Contents = append(m.Contents, Contents{"messages.json", "Messages", "Every message you wrote that the server can read, by room, newest first. A room without a name is one you can no longer see.", count})
	if unread > 0 {
		failed(fmt.Sprintf("Your messages in %d rooms could not all be read.", unread), errors.New("messages unreadable"))
	}

	if files {
		for kind, url := range map[string]string{"avatar": u.Avatar, "banner": u.Banner} {
			if s.src.Holds(url) {
				uploads = append(uploads, &upload{url: url, path: "files/" + kind + path.Ext(safeName(path.Base(url)))})
			}
		}
		saved, missing, done := 0, 0, map[string]bool{}
		for _, up := range uploads {
			if done[up.path] {
				continue // a file forwarded on is in several messages
			}
			done[up.path] = true
			err := s.copyFile(ctx, a, now, up)
			var gone *unreadableError
			switch {
			case err == nil:
				saved++
			case errors.As(err, &gone) && ctx.Err() == nil:
				missing++
				m.Incomplete = append(m.Incomplete, up.path+" could not be read and is not here.")
			default:
				return err
			}
			if err := a.breathe(); err != nil {
				return err
			}
		}
		if saved > 0 {
			m.Contents = append(m.Contents, Contents{"files/", "Files", "Your avatar and banner, and the files you attached to messages. messages.json says which message each belongs to.", saved})
		}
		if missing > 0 {
			failed(fmt.Sprintf("%d of your files could not be read.", missing), errors.New("files unreadable"))
		}
	}

	if err := a.json("export.json", now, m); err != nil {
		return err
	}
	index, err := a.create("index.html", zip.Deflate, now)
	if err != nil {
		return err
	}
	if err := indexTemplate.Execute(index, m); err != nil {
		return err
	}
	if err := a.zip.Close(); err != nil {
		return err
	}
	return a.flush()
}

type upload struct{ url, path string }

type fileRow struct {
	ID          string `json:"id"`
	Name        string `json:"name,omitempty"`
	ContentType string `json:"content_type,omitempty"`
	Size        int64  `json:"size"`
	URL         string `json:"url"`
	// Path is where the file is in this archive.
	Path string `json:"path,omitempty"`
}

type messageRow struct {
	ID        string            `json:"id"`
	SentAt    *time.Time        `json:"sent_at"`
	UpdatedAt *time.Time        `json:"updated_at,omitempty"`
	Text      string            `json:"text"`
	ReplyTo   string            `json:"reply_to_id,omitempty"`
	Forwarded map[string]string `json:"forwarded_from,omitempty"`
	Files     []fileRow         `json:"files,omitempty"`
	// Earlier is what the message said before, where its space keeps that.
	Earlier []earlierRow `json:"earlier_versions,omitempty"`
}

type earlierRow struct {
	WrittenAt *time.Time `json:"written_at"`
	Text      string     `json:"text"`
}

// plainPrefix marks a ciphertext that never was one: how clients once sent to rooms without
// encryption (PLAINTEXT_PREFIX in the web client).
const plainPrefix = "PLAIN:"

// textOf is a message's text, or sealed when only its readers' devices can recover it.
func textOf(m *messages.Message) (text string, sealed bool) {
	if m.Plaintext != "" || m.Ciphertext == "" {
		return m.Plaintext, false
	}
	text, plain := strings.CutPrefix(m.Ciphertext, plainPrefix)
	if !plain {
		return "", true
	}
	return text, false
}

// messages writes messages.json one message at a time: there may be more than fit in memory.
func (s *Service) messages(ctx context.Context, a *archive, now time.Time, u *auth.User, places []*Place, files bool, uploads *[]*upload) (count, encrypted, unread int, err error) {
	w, err := a.create("messages.json", zip.Deflate, now)
	if err != nil {
		return 0, 0, 0, err
	}
	var werr error
	put := func(text string) {
		if werr == nil {
			_, werr = io.WriteString(w, text)
		}
	}
	putJSON := func(v any) {
		b, err := json.Marshal(v)
		if werr == nil {
			werr = err
		}
		put(string(b))
	}
	put("{\n\"rooms\": [")
	firstRoom := true
	for _, p := range places {
		open, sealed, n := false, 0, 0
		begin := func() {
			if open {
				return
			}
			open = true
			if !firstRoom {
				put(",")
			}
			firstRoom = false
			put("\n{\"room\": ")
			putJSON(p)
			put(", \"messages\": [")
		}
		earlier, verr := s.src.Messages.Versions(ctx, p.id, u.ID)
		readErr := s.src.Messages.Each(ctx, p.id, u.ID, 0, func(msg *messages.Message) bool {
			begin()
			text, secret := textOf(msg)
			if secret {
				sealed++
				return werr == nil
			}
			row := messageRow{ID: id.Format(msg.ID), SentAt: when(msg.CreatedAt), Text: text}
			if msg.UpdatedAt.After(msg.CreatedAt) {
				row.UpdatedAt = when(msg.UpdatedAt)
			}
			if msg.ReplyToID != nil {
				row.ReplyTo = id.Format(*msg.ReplyToID)
			}
			if ref := msg.Reference(); ref != nil {
				row.Forwarded = map[string]string{"room_id": id.Format(ref.RoomID), "message_id": id.Format(ref.MessageID)}
			}
			for _, v := range earlier[msg.ID] {
				if v.WrittenAt.Before(msg.UpdatedAt) {
					row.Earlier = append(row.Earlier, earlierRow{WrittenAt: when(v.WrittenAt), Text: v.Plaintext})
				}
			}
			for _, att := range msg.Attachments() {
				f := fileRow{ID: att.ID, Name: att.Filename, ContentType: att.ContentType, Size: att.Size, URL: att.URL}
				if files && s.src.Holds(att.URL) {
					f.Path = "files/" + safeName(att.ID+"-"+att.Filename)
					*uploads = append(*uploads, &upload{url: att.URL, path: f.Path})
				}
				row.Files = append(row.Files, f)
			}
			if n > 0 {
				put(",")
			}
			n++
			put("\n  ")
			putJSON(row)
			if werr == nil {
				werr = a.breathe()
			}
			return werr == nil
		})
		if ctx.Err() != nil {
			return 0, 0, 0, ctx.Err()
		}
		if open {
			put(fmt.Sprintf("], \"encrypted_messages\": %d}", sealed))
		}
		if readErr == nil {
			readErr = verr
		}
		if readErr != nil && werr == nil {
			logger.Err("export", readErr, map[string]any{"stage": "messages", "user_id": u.ID, "room_id": p.id})
			unread++
		}
		if werr == nil {
			werr = a.breathe()
		}
		if werr != nil {
			return 0, 0, 0, werr
		}
		count += n
		encrypted += sealed
	}
	put("\n]\n}\n")
	return count, encrypted, unread, werr
}

// unreadableError is a file that could not be read, as opposed to an archive that could not be
// written.
type unreadableError struct{ err error }

func (e *unreadableError) Error() string { return e.err.Error() }

// A streamed zip entry cannot be retracted. Finish reading one upload before
// committing its name, without holding a large attachment in memory. Unlink
// the private scratch file before writing any bytes so even a crash clears it.
func (s *Service) copyFile(ctx context.Context, a *archive, now time.Time, up *upload) error {
	body, err := s.src.Open(ctx, up.url)
	if err != nil {
		return &unreadableError{err}
	}
	defer body.Close()
	tmp, err := os.CreateTemp("", "strafe-upload-*")
	if err != nil {
		return &unreadableError{err}
	}
	defer tmp.Close()
	if err := os.Remove(tmp.Name()); err != nil {
		return &unreadableError{err}
	}
	if _, err := io.Copy(tmp, body); err != nil {
		return &unreadableError{err}
	}
	if _, err := tmp.Seek(0, io.SeekStart); err != nil {
		return &unreadableError{err}
	}
	w, err := a.create(up.path, zip.Store, now)
	if err != nil {
		return err
	}
	_, err = io.Copy(w, tmp)
	return err
}

// safeName makes one path segment out of an uploader's file name: no separators, nothing
// Windows refuses, and never "." or "..", so unpacking stays inside its folder.
func safeName(name string) string {
	name = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) || strings.ContainsRune(`/\:*?"<>|`, r) {
			return '_'
		}
		return r
	}, name)
	if r := []rune(name); len(r) > 120 {
		// Keep the end, where the extension is, and the start, where the id is.
		name = string(r[:80]) + string(r[len(r)-40:])
	}
	name = strings.Trim(name, ". ")
	if name == "" {
		return "file"
	}
	return name
}
