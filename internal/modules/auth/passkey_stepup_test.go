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

	"github.com/go-webauthn/webauthn/protocol"
	"github.com/go-webauthn/webauthn/protocol/webauthncbor"
	"github.com/go-webauthn/webauthn/webauthn"
)

// softKey is an authenticator holding one passkey, bound to the host it was made on.
type softKey struct {
	t       *testing.T
	host    string
	id      []byte
	private ed25519.PrivateKey
	count   uint32
}

func (k *softKey) client(kind string, challenge protocol.URLEncodedBase64) []byte {
	b, err := json.Marshal(map[string]any{"type": kind, "challenge": challenge, "origin": "https://" + k.host})
	if err != nil {
		k.t.Fatal(err)
	}
	return b
}

func (k *softKey) authData(flags byte) []byte {
	rp := sha256.Sum256([]byte(k.host))
	return binary.BigEndian.AppendUint32(append(rp[:], flags), k.count)
}

func (k *softKey) response(fields map[string]string) json.RawMessage {
	id := base64.RawURLEncoding.EncodeToString(k.id)
	b, err := json.Marshal(map[string]any{"id": id, "rawId": id, "type": "public-key", "response": fields})
	if err != nil {
		k.t.Fatal(err)
	}
	return b
}

func (k *softKey) register(c *protocol.CredentialCreation) json.RawMessage {
	public, private, err := ed25519.GenerateKey(nil)
	if err != nil {
		k.t.Fatal(err)
	}
	k.private = private
	cose, err := webauthncbor.Marshal(map[int]any{1: 1, 3: -8, -1: 6, -2: []byte(public)})
	if err != nil {
		k.t.Fatal(err)
	}
	data := append(k.authData(0x45), make([]byte, 16)...)
	data = binary.BigEndian.AppendUint16(data, uint16(len(k.id)))
	data = append(append(data, k.id...), cose...)
	att, err := webauthncbor.Marshal(map[string]any{"fmt": "none", "attStmt": map[string]any{}, "authData": data})
	if err != nil {
		k.t.Fatal(err)
	}
	enc := base64.RawURLEncoding.EncodeToString
	return k.response(map[string]string{"clientDataJSON": enc(k.client("webauthn.create", c.Response.Challenge)), "attestationObject": enc(att)})
}

func (k *softKey) answer(a *protocol.CredentialAssertion) json.RawMessage {
	k.count++
	client, data := k.client("webauthn.get", a.Response.Challenge), k.authData(0x05)
	hash := sha256.Sum256(client)
	enc := base64.RawURLEncoding.EncodeToString
	return k.response(map[string]string{
		"clientDataJSON": enc(client), "authenticatorData": enc(data),
		"signature": enc(ed25519.Sign(k.private, append(append([]byte{}, data...), hash[:]...))),
	})
}

// keyRows stores passkeys; lose makes the next write take effect and still report an error.
type keyRows struct {
	totpFactors
	mu   sync.Mutex
	rows []WebAuthnCredentialRow
	lose error
}

func (r *keyRows) ListWebAuthnCredentials(context.Context, int64) ([]WebAuthnCredentialRow, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]WebAuthnCredentialRow(nil), r.rows...), nil
}

func (r *keyRows) CreateWebAuthnCredential(_ context.Context, row *WebAuthnCredentialRow) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.rows = append(r.rows, *row)
	err := r.lose
	r.lose = nil
	return err
}

func (r *keyRows) UpdateWebAuthnCredential(_ context.Context, prev WebAuthnCredentialRow, data []byte, _ time.Time) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	for i := range r.rows {
		if r.rows[i].CredentialID == prev.CredentialID {
			r.rows[i].Credential = data
		}
	}
	return nil
}

func (r *keyRows) GetWebAuthnCredential(_ context.Context, _ int64, id string) (*WebAuthnCredentialRow, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, row := range r.rows {
		if row.CredentialID == id {
			return &row, nil
		}
	}
	return nil, nil
}

func (r *keyRows) DeleteWebAuthnCredential(_ context.Context, _ int64, id string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	for i := range r.rows {
		if r.rows[i].CredentialID == id {
			r.rows = append(r.rows[:i], r.rows[i+1:]...)
			return nil
		}
	}
	return ErrWebAuthnCredentialNotFound
}

const keyHost = "chat.example.org"

func moveTo(t *testing.T, s *service, host string) {
	t.Helper()
	wa, err := webauthn.New(&webauthn.Config{RPID: host, RPDisplayName: "Test", RPOrigins: []string{"https://" + host}})
	if err != nil {
		t.Fatal(err)
	}
	s.webauthn = wa
}

func passkeyService(t *testing.T, backend string) (*service, *keyRows, *totpState) {
	t.Helper()
	s, st := addFactorService(t, backend)
	rows := &keyRows{totpFactors: s.tfrepo.(totpFactors)}
	s.tfrepo = rows
	return s, rows, st
}

// enroll adds a passkey; proof is needed when the account has a second factor already.
func enroll(t *testing.T, s *service, host, id string, proof ...StepUpInput) (*softKey, []string) {
	t.Helper()
	ctx := context.Background()
	c, err := s.BeginWebAuthnRegistration(ctx, factorUID, append(proof, StepUpInput{Password: factorPass})[0])
	if err != nil {
		t.Fatal(err)
	}
	k := &softKey{t: t, host: host, id: []byte(id)}
	codes, err := s.FinishWebAuthnRegistration(ctx, factorUID, "my key", k.register(c))
	if err != nil {
		t.Fatal(err)
	}
	return k, codes
}

var keyPerson = &User{ID: factorUID, Email: "person@example.org"}

// An account whose only second factor is a passkey confirms with it, and keeps its recovery
// codes for when the passkey is gone.
func TestPasskeyStepUp(t *testing.T) {
	for _, backend := range []string{"Redis", "regional"} {
		t.Run(backend, func(t *testing.T) {
			ctx := context.Background()
			s, rows, _ := passkeyService(t, backend)
			if _, err := s.BeginPasskeyStepUp(ctx, factorUID); !errors.Is(err, ErrWebAuthnCredentialNotFound) {
				t.Errorf("without a passkey: %v", err)
			}
			key, codes := enroll(t, s, keyHost, "key-one")
			begin := func() *protocol.CredentialAssertion {
				t.Helper()
				a, err := s.BeginPasskeyStepUp(ctx, factorUID)
				if err != nil {
					t.Fatal(err)
				}
				return a
			}
			try := func(in StepUpInput) error {
				_, err := s.StepUp(ctx, keyPerson, in)
				return err
			}

			if err := try(StepUpInput{Password: factorPass, Passkey: json.RawMessage(" null ")}); !errors.Is(err, ErrSecondFactorRequired) {
				t.Errorf("no factor: %v", err)
			}
			answer := key.answer(begin())
			if err := try(StepUpInput{Password: factorPass, RecoveryCode: codes[0], Passkey: answer}); !errors.Is(err, ErrStepUpBothCodes) {
				t.Errorf("two factors at once: %v", err)
			}
			// A mistyped password must not use the passkey's answer up.
			if err := try(StepUpInput{Password: "wrong", Passkey: answer}); !errors.Is(err, ErrInvalidCredentials) {
				t.Errorf("wrong password: %v", err)
			}
			if err := try(StepUpInput{Password: factorPass, Passkey: answer}); err != nil {
				t.Fatalf("with the passkey: %v", err)
			}
			if err := try(StepUpInput{Password: factorPass, Passkey: answer}); !errors.Is(err, ErrPasskeyStepUpExpired) {
				t.Errorf("the same answer again: %v", err)
			}
			if n, _ := s.tfrepo.CountUnusedRecoveryCodes(ctx, factorUID); n != len(codes) {
				t.Errorf("%d recovery codes left of %d", n, len(codes))
			}

			// An answer to another challenge, and one by a key the account does not have.
			stale := key.answer(begin())
			begin()
			if err := try(StepUpInput{Password: factorPass, Passkey: stale}); !errors.Is(err, ErrInvalidWebAuthnResponse) {
				t.Errorf("an answer to an older challenge: %v", err)
			}
			_, other, _ := ed25519.GenerateKey(nil)
			if err := try(StepUpInput{Password: factorPass, Passkey: (&softKey{t: t, host: keyHost, id: key.id, private: other, count: 50}).answer(begin())}); !errors.Is(err, ErrInvalidWebAuthnResponse) {
				t.Errorf("another key's signature: %v", err)
			}
			// What was given for signing in confirms nothing here.
			ch, err := s.beginPendingMFA(ctx, &User{ID: factorUID}, true)
			if err != nil {
				t.Fatal(err)
			}
			login, err := s.BeginWebAuthnLogin(ctx, ch.Token)
			if err != nil {
				t.Fatal(err)
			}
			if err := try(StepUpInput{Password: factorPass, Passkey: key.answer(login)}); !errors.Is(err, ErrPasskeyStepUpExpired) {
				t.Errorf("a sign-in's answer: %v", err)
			}

			// Bad answers are counted like wrong codes.
			for range emailChangeReauthMax {
				_ = try(StepUpInput{Password: factorPass, Passkey: key.response(nil)})
				begin()
			}
			if err := try(StepUpInput{Password: factorPass, Passkey: key.answer(begin())}); !errors.Is(err, ErrReauthLocked) {
				t.Errorf("after too many bad answers: %v", err)
			}
			_ = rows
		})
	}
}

// A passkey never works on another hostname. After the instance moves it still asks for the
// second step, and says that the passkey is not the way through it.
func TestPasskeysAfterTheInstanceMoved(t *testing.T) {
	ctx := context.Background()
	s, _, _ := passkeyService(t, "regional")
	s.srepo = &loginSessions{}
	key, codes := enroll(t, s, keyHost, "key-one")
	login := func() *MFAChallenge {
		t.Helper()
		res, err := s.Login(ctx, keyPerson.Email, factorPass, "", "")
		if err != nil {
			t.Fatal(err)
		}
		if res.MFA == nil || res.Token != "" {
			t.Fatal("signed in with the password alone")
		}
		return res.MFA
	}
	if m := login().Methods; len(m) != 1 || m[0] != "webauthn" {
		t.Errorf("before: methods %v", m)
	}

	moveTo(t, s, "new.example.net")
	ch := login()
	if len(ch.Methods) != 0 {
		t.Errorf("after: methods %v", ch.Methods)
	}
	if _, err := s.BeginWebAuthnLogin(ctx, ch.Token); !errors.Is(err, ErrWebAuthnCredentialNotFound) {
		t.Errorf("begin sign-in: %v", err)
	}
	if _, tok, err := s.VerifyRecoveryCodeLogin(ctx, ch.Token, codes[0], "", ""); err != nil || tok == "" {
		t.Errorf("recovery code: %v", err)
	}
	if _, err := s.StepUp(ctx, keyPerson, StepUpInput{Password: factorPass}); !errors.Is(err, ErrSecondFactorRequired) {
		t.Errorf("the old passkey stopped counting as a second factor: %v", err)
	}
	if _, err := s.BeginPasskeyStepUp(ctx, factorUID); !errors.Is(err, ErrWebAuthnCredentialNotFound) {
		t.Errorf("begin step-up: %v", err)
	}
	st, err := s.TwoFactorStatus(ctx, factorUID)
	if err != nil {
		t.Fatal(err)
	}
	if v := st.WebAuthnCredentials[0]; v.Usable || v.MadeOn != keyHost {
		t.Errorf("listed as %+v", v)
	}

	// The same security key can be added again for the new address, and both are listed.
	enroll(t, s, "new.example.net", "key-two", StepUpInput{Password: factorPass, RecoveryCode: codes[9]})
	if m := login().Methods; len(m) != 1 || m[0] != "webauthn" {
		t.Errorf("after adding again: methods %v", m)
	}
	st, _ = s.TwoFactorStatus(ctx, factorUID)
	if len(st.WebAuthnCredentials) != 2 || !st.WebAuthnCredentials[1].Usable || st.WebAuthnCredentials[1].MadeOn != "" {
		t.Errorf("listed as %+v", st.WebAuthnCredentials)
	}
	_ = key

	// Moving back brings the old one back.
	moveTo(t, s, keyHost)
	if m := login().Methods; len(m) != 1 {
		t.Errorf("moved back: methods %v", m)
	}
}

// A stored passkey that cannot be read must not keep anybody out who has another way in.
func TestUnreadablePasskeyDoesNotBlockSignIn(t *testing.T) {
	ctx := context.Background()
	s, rows, _ := passkeyService(t, "regional")
	_, codes := enroll(t, s, keyHost, "key-one")
	s.srepo = &loginSessions{}
	rows.rows[0].Credential = []byte("not json")
	res, err := s.Login(ctx, keyPerson.Email, factorPass, "", "")
	if err != nil || res.MFA == nil || len(res.MFA.Methods) != 0 {
		t.Fatalf("login %+v, %v", res, err)
	}
	if _, _, err := s.VerifyRecoveryCodeLogin(ctx, res.MFA.Token, codes[0], "", ""); err != nil {
		t.Errorf("recovery code: %v", err)
	}
	if st, err := s.TwoFactorStatus(ctx, factorUID); err != nil || st.WebAuthnCredentials[0].Usable {
		t.Errorf("status %+v, %v", st, err)
	}
}

type losingUsers struct {
	totpUsers
	lose *error
}

func (u losingUsers) SetTOTP(ctx context.Context, id int64, cipher string, enabled bool) error {
	_ = u.totpUsers.SetTOTP(ctx, id, cipher, enabled)
	if enabled {
		return *u.lose
	}
	return nil
}

// Storage can fail and still have written. A factor the person was told did not work, with
// recovery codes they were never shown, must not be left switched on.
func TestFailedEnrollmentLeavesNoFactor(t *testing.T) {
	ctx := context.Background()
	timeout := errors.New("storage timed out")
	s, rows, st := passkeyService(t, "regional")

	first, codes := enroll(t, s, keyHost, "first")
	proof := func() StepUpInput {
		code := codes[0]
		codes = codes[1:]
		return StepUpInput{Password: factorPass, RecoveryCode: code}
	}
	c, err := s.BeginWebAuthnRegistration(ctx, factorUID, proof())
	if err != nil {
		t.Fatal(err)
	}
	rows.lose = timeout
	if codes, err := s.FinishWebAuthnRegistration(ctx, factorUID, "", (&softKey{t: t, host: keyHost, id: []byte("second")}).register(c)); !errors.Is(err, timeout) || codes != nil {
		t.Errorf("passkey: %v", err)
	}
	if len(rows.rows) != 1 || string(first.id) != "first" {
		t.Errorf("%d passkeys stored, want the first only", len(rows.rows))
	}
	// Registering a key that is there already fails without removing it.
	if c, err = s.BeginWebAuthnRegistration(ctx, factorUID, proof()); err != nil {
		t.Fatal(err)
	}
	rows.lose = timeout
	if _, err := s.FinishWebAuthnRegistration(ctx, factorUID, "", (&softKey{t: t, host: keyHost, id: []byte("first")}).register(c)); !errors.Is(err, ErrInvalidWebAuthnResponse) {
		t.Errorf("the same passkey: %v", err)
	}
	if len(rows.rows) != 1 {
		t.Errorf("%d passkeys stored after registering one twice", len(rows.rows))
	}

	s.repo = losingUsers{s.repo.(totpUsers), &timeout}
	secret, _, err := s.SetupTOTP(ctx, factorUID, proof())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.EnableTOTP(ctx, factorUID, codeFor(t, secret)); !errors.Is(err, timeout) {
		t.Errorf("authenticator: %v", err)
	}
	if st.enabled {
		t.Error("the authenticator stayed on")
	}
}
