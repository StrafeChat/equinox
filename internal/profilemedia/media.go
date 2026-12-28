// Package profilemedia owns disposable user and space images, not arbitrary CDN URLs.
package profilemedia

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"io"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/gocql/gocql"
	"github.com/scylladb/gocqlx/v3"

	"github.com/StrafeChat/equinox/internal/config"
	"github.com/StrafeChat/equinox/internal/id"
	"github.com/StrafeChat/equinox/internal/logger"
	"github.com/StrafeChat/equinox/internal/nebula"
)

type Slot string

const (
	Avatar      Slot = "avatars"
	Banner      Slot = "banners"
	SpaceIcon   Slot = "spaces/icons"
	SpaceBanner Slot = "spaces/banners"
)
const namespace = "profile-media/"

var filename = regexp.MustCompile(`^[a-f0-9]{32}\.(png|jpe?g|gif|webp)$`)

func (s Slot) prefix(owner int64) string { return namespace + string(s) + "/" + id.Format(owner) + "/" }
func (s Slot) owns(owner int64, key string) bool {
	if s != Avatar && s != Banner && s != SpaceIcon && s != SpaceBanner {
		return false
	}
	name, ok := strings.CutPrefix(key, s.prefix(owner))
	return owner > 0 && ok && filename.MatchString(name)
}

// URL-only inputs cannot attach a disposable object to another profile or restore an
// already retired URL. Refuse ambiguous path syntax rather than guessing how a CDN
// normalizes it. Checking the path (not just one host alias) covers the internal URL too.
func Linkable(raw string) bool {
	if raw == "" {
		return true
	}
	u, err := url.Parse(raw)
	if err != nil || !u.IsAbs() || u.Host == "" || u.User != nil || (u.Scheme != "https" && u.Scheme != "http") {
		return false
	}
	if strings.ContainsAny(u.Path, "%\\") || strings.Contains(u.Path, "//") {
		return false
	}
	for _, seg := range strings.Split(u.Path, "/") {
		if seg == "." || seg == ".." || strings.EqualFold(seg, "profile-media") {
			return false
		}
	}
	return true
}

type Index interface {
	Tracked(context.Context, int64, Slot, string) (bool, error)
	Remember(ctx context.Context, owner int64, s Slot, key string) error
	Retire(ctx context.Context, owner int64, s Slot, key string) error
	Forget(ctx context.Context, owner int64, s Slot, key string) error
	Keys(ctx context.Context, owner int64, s Slot) ([]string, error)
}
type Manifest struct{ DB gocqlx.Session }

func (m Manifest) Tracked(ctx context.Context, o int64, s Slot, key string) (bool, error) {
	q := m.DB.Session.Query("SELECT object_key FROM profile_image_uploads WHERE owner_id = ? AND slot = ? AND object_key = ?", o, string(s), key).WithContext(ctx).Consistency(gocql.Quorum)
	defer q.Release()
	var got string
	err := q.Scan(&got)
	if err == gocql.ErrNotFound {
		return false, nil
	}
	return got == key && err == nil, err
}

func (m Manifest) Remember(ctx context.Context, o int64, s Slot, k string) error {
	q := m.DB.Session.Query("INSERT INTO profile_image_uploads (owner_id, slot, object_key) VALUES (?, ?, ?) IF NOT EXISTS", o, string(s), k).WithContext(ctx).Consistency(gocql.Quorum)
	defer q.Release()
	ok, err := q.SerialConsistency(gocql.Serial).MapScanCAS(map[string]any{})
	if err == nil && !ok {
		return fmt.Errorf("upload key already reserved")
	}
	return err
}
func (m Manifest) Forget(ctx context.Context, o int64, s Slot, k string) error {
	q := m.DB.Session.Query("DELETE FROM profile_image_uploads WHERE owner_id = ? AND slot = ? AND object_key = ?", o, string(s), k).WithContext(ctx).Consistency(gocql.Quorum)
	defer q.Release()
	if err := q.Exec(); err != nil {
		return err
	}
	return m.forgetRetired(ctx, o, k)
}
func (m Manifest) Keys(ctx context.Context, o int64, s Slot) ([]string, error) {
	q := m.DB.Session.Query("SELECT object_key FROM profile_image_uploads WHERE owner_id = ? AND slot = ?", o, string(s)).WithContext(ctx).Consistency(gocql.Quorum)
	defer q.Release()
	it := q.Iter()
	var out []string
	var k string
	for it.Scan(&k) {
		out = append(out, k)
	}
	return out, it.Close()
}

type Store struct {
	Config config.NebulaConfig
	Index  Index
}

func (s Store) Put(ctx context.Context, owner int64, slot Slot, ext, mime string, body io.Reader, size int64) (string, error) {
	if s.Index == nil {
		return "", fmt.Errorf("profile image manifest not configured")
	}
	var nonce [16]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return "", err
	}
	key := slot.prefix(owner) + hex.EncodeToString(nonce[:]) + ext
	if !slot.owns(owner, key) {
		return "", fmt.Errorf("invalid profile image key")
	}
	// No public URL can point here yet. A failed PUT may still have stored the bytes.
	if err := s.Index.Remember(ctx, owner, slot, key); err != nil {
		return "", err
	}
	if err := nebula.Put(ctx, s.Config.BaseURL, s.Config.UploadSecret, key, body, mime, size); err != nil {
		s.remove(ctx, owner, slot, key)
		return "", err
	}
	return nebula.ObjectURL(s.Config.BaseURL, s.Config.PublicURL, key), nil
}

// Release is called for a confirmed predecessor, or a fresh upload known never to
// have reached the pointer write. An ambiguous database/relay result is not proof.
func (s Store) Release(ctx context.Context, owner int64, slot Slot, raw string) {
	if s.Index == nil {
		return
	}
	for _, base := range []string{s.Config.PublicURL, s.Config.BaseURL} {
		base = strings.TrimRight(strings.TrimSpace(base), "/")
		if key, ok := strings.CutPrefix(raw, base+"/v1/"); base != "" && ok && slot.owns(owner, key) {
			work, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
			defer cancel()
			tracked, err := s.Index.Tracked(work, owner, slot, key)
			if err != nil {
				logger.Err("profilemedia", err, map[string]any{"stage": "check ownership", "owner_id": owner})
				return
			}
			if !tracked {
				return
			}
			s.remove(ctx, owner, slot, key)
			return
		}
	}
}

// Purge is for a confirmed deletion of the local owner. Includes uploads retained
// on an ambiguous outcome, interrupted replacements and failed Nebula deletes.
func (s Store) Purge(ctx context.Context, owner int64, slots ...Slot) {
	if s.Index == nil {
		return
	}
	for _, slot := range slots {
		keys, err := s.Index.Keys(ctx, owner, slot)
		if err != nil {
			logger.Err("profilemedia", err, map[string]any{"stage": "list", "owner_id": owner})
			continue
		}
		for _, key := range keys {
			if slot.owns(owner, key) {
				s.remove(ctx, owner, slot, key)
			}
		}
	}
}
func (s Store) remove(parent context.Context, owner int64, slot Slot, key string) {
	if s.Index == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(parent), 10*time.Second)
	defer cancel()
	if err := s.Index.Retire(ctx, owner, slot, key); err != nil {
		logger.Err("profilemedia", err, map[string]any{"stage": "record retirement", "owner_id": owner})
	}
	// If uploads/deletes are temporarily unconfigured, keep the intent until a
	// configured worker can reach the same store again.
	if strings.TrimSpace(s.Config.BaseURL) == "" || strings.TrimSpace(s.Config.UploadSecret) == "" {
		return
	}
	s.removeRetired(ctx, owner, slot, key)
}
func (s Store) removeRetired(parent context.Context, owner int64, slot Slot, key string) {
	ctx, cancel := context.WithTimeout(parent, 10*time.Second)
	defer cancel()
	err := nebula.Delete(ctx, s.Config.BaseURL, s.Config.UploadSecret, key)
	if err == nil {
		err = s.Index.Forget(ctx, owner, slot, key)
	}
	if err != nil {
		logger.Err("profilemedia", err, map[string]any{"stage": "release", "owner_id": owner, "slot": slot})
	}
}
