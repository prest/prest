package connection

import (
	"errors"
	"testing"
	"time"

	"github.com/ncruces/go-sqlite3"
	"github.com/stretchr/testify/require"
)

type fakeSession struct {
	steps      []string
	timeout    time.Duration
	attached   int
	limits     map[sqlite3.LimitCategory]int
	requested  map[sqlite3.DBConfig][]bool
	ignore     map[sqlite3.DBConfig]bool
	fail       string
	authorizer authorizerFunc
}

var errStep = errors.New("step failed")

func (f *fakeSession) step(name string) error {
	f.steps = append(f.steps, name)
	if f.fail == name {
		return errStep
	}
	return nil
}

func (f *fakeSession) Limit(id sqlite3.LimitCategory, value int) int {
	if f.limits == nil {
		f.limits = map[sqlite3.LimitCategory]int{}
	}
	f.limits[id] = value
	if id == sqlite3.LIMIT_ATTACHED {
		_ = f.step("limit attached")
		f.attached = value
	}
	return 10
}

func (f *fakeSession) Config(op sqlite3.DBConfig, arg ...bool) (bool, error) {
	names := map[sqlite3.DBConfig]string{
		sqlite3.DBCONFIG_DEFENSIVE:      "defensive",
		sqlite3.DBCONFIG_TRUSTED_SCHEMA: "trusted schema",
		sqlite3.DBCONFIG_ENABLE_FKEY:    "foreign keys",
	}
	if f.requested == nil {
		f.requested = map[sqlite3.DBConfig][]bool{}
	}
	f.requested[op] = append(f.requested[op], arg...)
	err := f.step(names[op])
	if f.ignore[op] {
		return !arg[0], err
	}
	return arg[0], err
}

func (f *fakeSession) BusyTimeout(d time.Duration) error {
	f.timeout = d
	return f.step("busy timeout")
}

func (f *fakeSession) SetAuthorizer(cb authorizerFunc) error {
	f.authorizer = cb
	return f.step("authorizer")
}

func (f *fakeSession) modules() ([]string, error) {
	return []string{"Generate_Series"}, f.step("modules")
}

var hardeningSteps = []string{
	"limit attached", "defensive", "trusted schema", "foreign keys", "busy timeout", "modules", "authorizer",
}

func TestApplyHardening_Order(t *testing.T) {
	t.Parallel()
	f := &fakeSession{attached: -1}
	require.NoError(t, applyHardening(f, f.modules))
	require.Equal(t, hardeningSteps, f.steps)
	require.Zero(t, f.attached)
	require.Equal(t, 5*time.Second, f.timeout)
	require.Equal(t, sqlite3.AUTH_DENY, f.authorizer(sqlite3.AUTH_READ, "generate_series", "value", "main", ""))
}

// The fake answers with the value it was asked for, as SQLite does, so a setting
// requested the wrong way round looks applied. Only the request shows it.
func TestApplyHardening_RequestsTheExactValues(t *testing.T) {
	t.Parallel()
	f := &fakeSession{}
	require.NoError(t, applyHardening(f, f.modules))
	require.Equal(t, map[sqlite3.DBConfig][]bool{
		sqlite3.DBCONFIG_DEFENSIVE:      {true},
		sqlite3.DBCONFIG_ENABLE_FKEY:    {true},
		sqlite3.DBCONFIG_TRUSTED_SCHEMA: {false},
	}, f.requested)
	require.Equal(t, map[sqlite3.LimitCategory]int{sqlite3.LIMIT_ATTACHED: 0}, f.limits)
	require.Equal(t, 5*time.Second, f.timeout)
}

func TestApplyHardening_StopsAtTheFirstFailure(t *testing.T) {
	t.Parallel()
	for i, name := range hardeningSteps[1:] {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := &fakeSession{fail: name}
			require.ErrorIs(t, applyHardening(f, f.modules), errStep)
			require.Equal(t, hardeningSteps[:i+2], f.steps)
		})
	}
}

func TestApplyHardening_RefusesASettingThatDidNotTakeEffect(t *testing.T) {
	t.Parallel()
	for _, op := range []sqlite3.DBConfig{
		sqlite3.DBCONFIG_DEFENSIVE, sqlite3.DBCONFIG_TRUSTED_SCHEMA, sqlite3.DBCONFIG_ENABLE_FKEY,
	} {
		f := &fakeSession{ignore: map[sqlite3.DBConfig]bool{op: true}}
		require.Error(t, applyHardening(f, f.modules))
		require.Nil(t, f.authorizer)
	}
}

func TestAuthorizer(t *testing.T) {
	t.Parallel()
	allow := newAuthorizer([]string{"generate_series", "Dbstat"})
	tests := []struct {
		name   string
		action sqlite3.AuthorizerActionCode
		third  string
		want   sqlite3.AuthorizerReturnCode
	}{
		{"attach", sqlite3.AUTH_ATTACH, "/tmp/x.db", sqlite3.AUTH_DENY},
		{"detach", sqlite3.AUTH_DETACH, "x", sqlite3.AUTH_DENY},
		{"read of a module", sqlite3.AUTH_READ, "generate_series", sqlite3.AUTH_DENY},
		{"read of a module in another case", sqlite3.AUTH_READ, "GENERATE_Series", sqlite3.AUTH_DENY},
		{"module listed in another case", sqlite3.AUTH_READ, "dbstat", sqlite3.AUTH_DENY},
		{"read of a table", sqlite3.AUTH_READ, "orders", sqlite3.AUTH_OK},
		{"write to a table", sqlite3.AUTH_INSERT, "orders", sqlite3.AUTH_OK},
		{"select", sqlite3.AUTH_SELECT, "", sqlite3.AUTH_OK},
		{"transaction", sqlite3.AUTH_TRANSACTION, "BEGIN", sqlite3.AUTH_OK},
		{"pragma query_only", sqlite3.AUTH_PRAGMA, "query_only", sqlite3.AUTH_OK},
		{"pragma in upper case", sqlite3.AUTH_PRAGMA, "QUERY_ONLY", sqlite3.AUTH_OK},
		{"pragma defer_foreign_keys", sqlite3.AUTH_PRAGMA, "defer_foreign_keys", sqlite3.AUTH_OK},
		{"pragma table_list", sqlite3.AUTH_PRAGMA, "table_list", sqlite3.AUTH_OK},
		{"pragma table_xinfo", sqlite3.AUTH_PRAGMA, "table_xinfo", sqlite3.AUTH_OK},
		{"pragma database_list", sqlite3.AUTH_PRAGMA, "database_list", sqlite3.AUTH_DENY},
		{"pragma journal_mode", sqlite3.AUTH_PRAGMA, "journal_mode", sqlite3.AUTH_DENY},
		{"pragma foreign_keys", sqlite3.AUTH_PRAGMA, "foreign_keys", sqlite3.AUTH_DENY},
		{"pragma trusted_schema", sqlite3.AUTH_PRAGMA, "Trusted_Schema", sqlite3.AUTH_DENY},
		{"pragma without a name", sqlite3.AUTH_PRAGMA, "", sqlite3.AUTH_DENY},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tt.want, allow(tt.action, tt.third, "", "main", ""))
		})
	}
}
