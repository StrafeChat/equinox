package auth

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/go-webauthn/webauthn/protocol/webauthncbor"
	"github.com/go-webauthn/webauthn/webauthn"
)

type passkeyStore struct {
	TwoFactorRepository
	row      WebAuthnCredentialRow
	writeErr error
	writes   int
}

func (r *passkeyStore) ListWebAuthnCredentials(context.Context, int64) ([]WebAuthnCredentialRow, error) {
	return []WebAuthnCredentialRow{r.row}, nil
}

func (r *passkeyStore) UpdateWebAuthnCredential(ctx context.Context, previous WebAuthnCredentialRow, data []byte, at time.Time) error {
	if string(previous.Credential) != string(r.row.Credential) || previous.CredentialID != r.row.CredentialID || previous.UserID != r.row.UserID {
		return errors.New("wrong credential")
	}
	r.writes++
	return r.writeErr
}

// Exercise real assertion validation with a local test authenticator.
func TestPasskeyLoginCounter(t *testing.T) {
	unavailable := errors.New("storage unavailable")
	for _, tc := range []struct {
		name            string
		stored, current uint32
		previousWarning bool
		writeErr, want  error
	}{
		{"advances", 5, 6, false, nil, nil},
		{"no counter", 0, 0, false, nil, nil},
		{"repeated", 5, 5, false, nil, ErrInvalidWebAuthnResponse},
		{"decreased", 5, 4, false, nil, ErrInvalidWebAuthnResponse},
		{"previous warning with fresh counter", 5, 6, true, nil, nil},
		{"write failure", 5, 6, false, unavailable, unavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			s, users := ssoTestService(t, "off")
			u := &User{ID: 101, Username: "tester"}
			users.add(u)
			s.authState = newMemEphemeralStore()
			sessions := &loginSessions{}
			s.srepo = sessions
			const host = "chat.example.org"
			wa, err := webauthn.New(&webauthn.Config{RPID: host, RPDisplayName: "Test", RPOrigins: []string{"https://" + host}})
			if err != nil {
				t.Fatal(err)
			}
			s.webauthn = wa
			public, private, err := ed25519.GenerateKey(nil)
			if err != nil {
				t.Fatal(err)
			}
			// COSE OKP key, EdDSA algorithm, Ed25519 curve.
			key, err := webauthncbor.Marshal(map[int]any{1: 1, 3: -8, -1: 6, -2: []byte(public)})
			if err != nil {
				t.Fatal(err)
			}
			enc := base64.RawURLEncoding.EncodeToString
			id := []byte("test-key")
			data, err := json.Marshal(webauthn.Credential{ID: id, PublicKey: key, Authenticator: webauthn.Authenticator{SignCount: tc.stored, CloneWarning: tc.previousWarning}})
			if err != nil {
				t.Fatal(err)
			}
			store := &passkeyStore{TwoFactorRepository: s.tfrepo, row: WebAuthnCredentialRow{UserID: u.ID, CredentialID: enc(id), Credential: data}, writeErr: tc.writeErr}
			s.tfrepo = store
			ch, err := s.beginPendingMFA(ctx, u, true)
			if err != nil {
				t.Fatal(err)
			}
			req, err := s.BeginWebAuthnLogin(ctx, ch.Token)
			if err != nil {
				t.Fatal(err)
			}
			client, err := json.Marshal(map[string]any{"type": "webauthn.get", "challenge": req.Response.Challenge, "origin": "https://" + host})
			if err != nil {
				t.Fatal(err)
			}
			rp, hash := sha256.Sum256([]byte(host)), sha256.Sum256(client)
			auth := binary.BigEndian.AppendUint32(append(rp[:], 0x05), tc.current)
			sig := ed25519.Sign(private, append(auth, hash[:]...))
			body, err := json.Marshal(map[string]any{"id": enc(id), "rawId": enc(id), "type": "public-key", "response": map[string]string{
				"clientDataJSON": enc(client), "authenticatorData": enc(auth), "signature": enc(sig),
			}})
			if err != nil {
				t.Fatal(err)
			}
			// Submit the same signed assertion twice. Only one request may
			// reach counter handling, even for a key with no counter.
			var results [2]struct {
				token string
				err   error
			}
			var wg sync.WaitGroup
			for i := range results {
				wg.Go(func() {
					_, results[i].token, results[i].err = s.FinishWebAuthnLogin(ctx, ch.Token, body, "", "")
				})
			}
			wg.Wait()
			first, replay := results[0], results[1]
			if errors.Is(first.err, ErrMFATokenInvalid) {
				first, replay = replay, first
			}
			if !errors.Is(replay.err, ErrMFATokenInvalid) || replay.token != "" {
				t.Errorf("repeat submission: error %v, issued token %t", replay.err, replay.token != "")
			}
			if !errors.Is(first.err, tc.want) || (first.token != "") != (tc.want == nil) || (sessions.issued == 1) != (tc.want == nil) {
				t.Errorf("error %v, sessions %d, want error %v", first.err, sessions.issued, tc.want)
			}
			wantWrites := 1
			if tc.want == ErrInvalidWebAuthnResponse {
				wantWrites = 0
			}
			if store.writes != wantWrites {
				t.Errorf("counter writes %d, want %d", store.writes, wantWrites)
			}
		})
	}
}

func TestPasskeyUpdateScylla(t *testing.T) {
	users, db := scyllaChangeEmailRepo(t)
	if err := db.Query("CREATE TABLE webauthn_credentials_by_user (user_id bigint, credential_id text, credential blob, name text, created_at timestamp, last_used_at timestamp, PRIMARY KEY (user_id,credential_id))").Exec(); err != nil {
		t.Fatal(err)
	}
	tf := NewTwoFactorRepository(users.session)
	ctx := context.Background()
	row := &WebAuthnCredentialRow{UserID: 101, CredentialID: "key", Credential: []byte("old")}
	if err := tf.CreateWebAuthnCredential(ctx, row); err != nil {
		t.Fatal(err)
	}
	if err := tf.UpdateWebAuthnCredential(ctx, *row, []byte("new"), time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := tf.CreateWebAuthnCredential(ctx, row); !errors.Is(err, ErrInvalidWebAuthnResponse) {
		t.Errorf("duplicate registration: %v", err)
	}
	if err := tf.UpdateWebAuthnCredential(ctx, *row, []byte("stale"), time.Now()); !errors.Is(err, ErrInvalidWebAuthnResponse) {
		t.Errorf("stale update: %v", err)
	}
	current, err := tf.GetWebAuthnCredential(ctx, 101, "key")
	if err != nil || current == nil || string(current.Credential) != "new" || current.LastUsedAt.IsZero() {
		t.Fatalf("updated credential: %+v, err=%v", current, err)
	}
	if err := tf.DeleteWebAuthnCredential(ctx, 101, "key"); err != nil {
		t.Fatal(err)
	}
	if err := tf.UpdateWebAuthnCredential(ctx, *current, []byte("late"), time.Now()); !errors.Is(err, ErrInvalidWebAuthnResponse) {
		t.Errorf("late update: %v", err)
	}
	if got, err := tf.GetWebAuthnCredential(ctx, 101, "key"); err != nil || got != nil {
		t.Errorf("removed key present=%v, err=%v", got != nil, err)
	}
}
