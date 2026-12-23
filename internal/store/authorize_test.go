package store

// Authorize reports whether the secret grants perm on account/cache now.
func (db *DB) Authorize(secret, account, cache, perm string, now int64) bool {
	t, ok := db.TokenBySecret(secret, now)
	return ok && t.Allows(perm, account, cache)
}
