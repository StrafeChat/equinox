-- An optional passphrase that opens the key backup, alongside the recovery code (Matrix's
-- secret storage does the same: a passphrase run through PBKDF2-SHA-512 is a second way to
-- the same key). `passphrase_wrapped_private_key` is the backup's private key, AES-256-GCM
-- encrypted under a key derived from the passphrase with `passphrase_iterations` rounds of
-- PBKDF2-SHA-512 over `passphrase_salt`. Ciphertext to the server, like the recovery-code
-- copy; empty when the account has not set a passphrase. Purely additive.
ALTER TABLE key_backup_versions ADD passphrase_wrapped_private_key text;
ALTER TABLE key_backup_versions ADD passphrase_salt text;
ALTER TABLE key_backup_versions ADD passphrase_iterations int;
