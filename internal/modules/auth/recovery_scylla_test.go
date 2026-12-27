package auth

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/pquerna/otp/totp"
)

func TestRecoveryLifecycleScylla(t *testing.T) {
	users, db := scyllaChangeEmailRepo(t)
	if err := db.Query("CREATE TABLE recovery_codes_by_user (user_id bigint, code_hash text, used_at timestamp, created_at timestamp, PRIMARY KEY(user_id,code_hash))").Exec(); err != nil {
		t.Fatal(err)
	}
	tf := NewTwoFactorRepository(users.session)
	ctx := context.Background()
	if err := tf.CreateRecoveryCodes(ctx, 101, []string{"old", "spent"}); err != nil {
		t.Fatal(err)
	}
	if ok, err := tf.ConsumeRecoveryCode(ctx, 101, "spent"); err != nil || !ok {
		t.Fatalf("first use: %t, %v", ok, err)
	}
	if ok, err := tf.ConsumeRecoveryCode(ctx, 101, "spent"); err != nil || ok {
		t.Fatalf("second use: %t, %v", ok, err)
	}
	if err := tf.CreateRecoveryCodes(ctx, 101, []string{"fresh"}); err != nil {
		t.Fatal(err)
	}
	if ok, err := tf.ConsumeRecoveryCode(ctx, 101, "old"); err != nil || ok {
		t.Errorf("retired code accepted: %t, %v", ok, err)
	}
	if n, err := tf.CountUnusedRecoveryCodes(ctx, 101); err != nil || n != 1 {
		t.Errorf("replacement count %d: %v", n, err)
	}
	// A conflicting replacement must not even partially apply.
	if err := tf.CreateRecoveryCodes(ctx, 101, []string{"another", "fresh"}); err == nil {
		t.Fatal("accepted overlapping replacement")
	}
	if ok, err := tf.ConsumeRecoveryCode(ctx, 101, "another"); ok || err != nil {
		t.Fatalf("partial replacement: %t, %v", ok, err)
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if err := tf.CreateRecoveryCodes(cancelled, 101, []string{"cancelled"}); !errors.Is(err, context.Canceled) {
		t.Errorf("cancelled replacement: %v", err)
	}
	if ok, err := tf.ConsumeRecoveryCode(ctx, 101, "fresh"); err != nil || !ok {
		t.Errorf("previous set lost: %t, %v", ok, err)
	}
}

// Two API processes using the same account must agree on the first enrollment.
func TestFactorChangesScylla(t *testing.T) {
	users, db := scyllaChangeEmailRepo(t)
	for _, stmt := range []string{
		"CREATE TABLE recovery_codes_by_user (user_id bigint, code_hash text, used_at timestamp, created_at timestamp, PRIMARY KEY(user_id,code_hash))",
		"CREATE TABLE auth_ephemeral_state (namespace text, key text, value blob, count bigint, expires_at timestamp, PRIMARY KEY ((namespace, key)))",
		"ALTER TABLE users ADD totp_enabled boolean",
		"ALTER TABLE users ADD totp_secret text",
		"CREATE TABLE webauthn_credentials_by_user (user_id bigint, credential_id text, credential blob, name text, created_at timestamp, last_used_at timestamp, PRIMARY KEY (user_id,credential_id))",
	} {
		if err := db.Query(stmt).Exec(); err != nil {
			t.Fatal(err)
		}
	}
	ctx := context.Background()
	const uid = 101
	seedEmailUser(t, db, uid, "test@example.org")
	s, _ := ssoTestService(t, "off")
	s.tfrepo = NewTwoFactorRepository(users.session)
	s.repo = users
	s.cfg.TwoFactor.TOTPEncryptionKey = strings.Repeat("ab", 32)
	s.authState = newMemEphemeralStore()
	// Stale codes left by earlier versions must not be reused on first enrollment.
	if err := s.tfrepo.CreateRecoveryCodes(ctx, uid, []string{"stale"}); err != nil {
		t.Fatal(err)
	}
	if _, err := AdminRegenerateRecoveryCodes(ctx, s.tfrepo, uid); !errors.Is(err, ErrNoSecondFactor) {
		t.Fatalf("regeneration with no factors: %v", err)
	}
	key, err := totp.Generate(totp.GenerateOpts{Issuer: "Test", AccountName: "person"})
	if err != nil {
		t.Fatal(err)
	}
	secret := key.Secret()
	encrypted, err := encryptTOTPSecret(s.cfg.TwoFactor.TOTPEncryptionKey, secret)
	if err != nil {
		t.Fatal(err)
	}
	if err := users.SetTOTP(ctx, uid, encrypted, false); err != nil {
		t.Fatal(err)
	}
	if err := s.startTOTPSetup(ctx, uid, encrypted); err != nil {
		t.Fatal(err)
	}
	code, err := totp.GenerateCode(secret, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	other := NewTwoFactorRepository(users.session)
	_, release, err := other.BeginFactorChange(ctx, uid)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.EnableTOTP(ctx, uid, code); !errors.Is(err, ErrFactorChangeBusy) {
		t.Fatalf("concurrent enrollment: %v", err)
	}
	release()
	codes, err := s.EnableTOTP(ctx, uid, code)
	if err != nil || len(codes) != recoveryCodeCount {
		t.Fatalf("first enrollment: %d codes, %v", len(codes), err)
	}
	if ok, err := other.ConsumeRecoveryCode(ctx, uid, "stale"); ok || err != nil {
		t.Fatalf("stale code: %v %v", ok, err)
	}
	if more, err := prepareRecoveryCodes(ctx, other, uid); err != nil || len(more) != 0 {
		t.Fatalf("second factor replaced codes: %v", err)
	}
	if n, err := other.CountUnusedRecoveryCodes(ctx, uid); n != recoveryCodeCount || err != nil {
		t.Fatalf("count: %d, %v", n, err)
	}
	if _, err := AdminRegenerateRecoveryCodes(ctx, other, uid); err != nil {
		t.Fatal(err)
	}
	if ok, err := other.ConsumeRecoveryCode(ctx, uid, hashRecoveryCode(codes[0])); ok || err != nil {
		t.Fatalf("old batch survived: %v, %v", ok, err)
	}
	if err := other.CreateRecoveryCodes(ctx, uid, nil); err != nil {
		t.Fatal(err)
	}
	if n, err := other.CountUnusedRecoveryCodes(ctx, uid); n != 0 || err != nil {
		t.Fatalf("count after removal: %d, %v", n, err)
	}
}
