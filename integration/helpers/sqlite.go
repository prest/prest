package helpers

import "testing"

func SQLiteWALServerURL(t *testing.T) string {
	t.Helper()
	return envURL(t, "PREST_SQLITE_WAL_TEST_URL")
}

func SQLiteACLServerURL(t *testing.T) string {
	t.Helper()
	return envURL(t, "PREST_SQLITE_ACL_TEST_URL")
}

func SQLiteReadOnlyServerURL(t *testing.T) string {
	t.Helper()
	return envURL(t, "PREST_SQLITE_READONLY_TEST_URL")
}

func SQLiteDataDir(t *testing.T) string {
	t.Helper()
	return storeDir(t, "PREST_TEST_URL", "PREST_SQLITE_DATA_DIR")
}
