//lint:file-ignore SA1019 GetScript and ParseScript are deprecated but still public, so they stay tested.

package postgres_test

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/prest/prest/v2/adapters"
	"github.com/prest/prest/v2/adapters/postgres"
	"github.com/prest/prest/v2/integration/helpers"
)

func TestValidGetScript(t *testing.T) {
	t.Parallel()
	testCfg := setupTestDB(t)
	var testCases = []struct {
		description string
		method      string
		path        string
		file        string
		err         error
	}{
		{"Get script file by GET Method", "GET", "fulltable", "get_all", nil},
		{"Get script file by POST Method", "POST", "fulltable", "write_all", nil},
		{"Get script file by PUT Method", "PUT", "fulltable", "put_all", nil},
		{"Get script file by PATCH Method", "PATCH", "fulltable", "patch_all", nil},
		{"Get script file by DELETE Method", "DELETE", "fulltable", "delete_all", nil},
	}

	for _, tc := range testCases {
		t.Log(tc.description)
		_, err := testCfg.Adapter.GetScript(tc.method, tc.path, tc.file)
		if err != tc.err {
			t.Errorf("expected no errors, but got %s", err)
		}
	}
}

func TestInvalidGetScript(t *testing.T) {
	t.Parallel()
	testCfg := setupTestDB(t)
	var testCases = []struct {
		description string
		method      string
		path        string
		file        string
	}{
		{"Try get a script with INVALID HTTP Method", "ANY", "fulltable", "delete_all"},
		{"Try get a script noexistent", "GET", "fulltable", "dloohot_all"},
		{"Try get a script with nonexistent folder", "GET", "sasalla", "get_all"},
	}

	for _, tc := range testCases {
		t.Log(tc.description)
		_, err := testCfg.Adapter.GetScript(tc.method, tc.path, tc.file)
		if err == nil {
			t.Errorf("expected no error, but got %s", err)
		}
	}
}

func TestParseScriptInvalid(t *testing.T) {
	t.Parallel()
	testCfg := setupTestDB(t)
	templateData := map[string]interface{}{}
	templateData["field1"] = "abc"

	scriptPath := filepath.Join(testCfg.QueriesPath, "fulltable", "%s")
	t.Log("Parse script with get_all file")
	sql, _, err := testCfg.Adapter.ParseScript(fmt.Sprintf(scriptPath, "get_all.read.sql"), templateData)
	if err != nil {
		t.Errorf("expected no error, but got: %v", err)
	}

	if sql != "SELECT * FROM test7 WHERE name = 'abc'" {
		t.Errorf("SQL unexpected, got: %s", sql)
	}
}

func TestParseScriptSyntaxInvalid(t *testing.T) {
	t.Parallel()
	testCfg := setupTestDB(t)
	templateData := map[string]interface{}{}
	templateData["field1"] = 1
	scriptPath := filepath.Join(testCfg.QueriesPath, "fulltable", "%s")
	_, _, err := testCfg.Adapter.ParseScript(fmt.Sprintf(scriptPath, "parse_syntax_invalid.read.sql"), templateData)
	if err == nil {
		t.Fatal("expected parse error, got nil")
	}
	if !strings.Contains(err.Error(), "could not parse template") {
		t.Errorf("expected error containing %q, got: %v", "could not parse template", err)
	}
}

func TestParseScript(t *testing.T) {
	t.Parallel()
	testCfg := setupTestDB(t)
	templateData := map[string]interface{}{}
	templateData["field1"] = []string{"abc", "test"}

	scriptPath := filepath.Join(testCfg.QueriesPath, "fulltable", "%s")

	t.Log("Parse script with get_all_slice file")
	sql, _, err := testCfg.Adapter.ParseScript(fmt.Sprintf(scriptPath, "get_all_slice.read.sql"), templateData)
	if err != nil {
		t.Errorf("expected no error, but got: %v", err)
	}

	if sql != "SELECT * FROM test7 WHERE name IN ('abc', 'test')" {
		t.Errorf("SQL unexpected, got: %s", sql)
	}
}

// cleanupTest7Rows deletes, when the test ends, every test7 row whose name
// starts with the test's own unique name. Best effort: the rows are the test's own.
func cleanupTest7Rows(t *testing.T, a adapters.Adapter, name string) {
	t.Helper()
	t.Cleanup(func() {
		if sc := postgres.WriteSQLExported(a, "DELETE FROM test7 WHERE name LIKE $1", []interface{}{name + "%"}); sc.Err() != nil {
			t.Logf("cleanup of test7 rows %q: %v", name, sc.Err())
		}
	})
}

func TestWriteSQL(t *testing.T) {
	t.Parallel()
	a := testAdapter(t)
	// Every row this test writes carries its own unique name, so parallel tests
	// and other packages never see or change it.
	name := helpers.UniqueName(t, "write_sql")
	cleanupTest7Rows(t, a, name)
	var testValidCases = []struct {
		description string
		sql         string
		values      []interface{}
		pass        bool
	}{
		{"Execute a valid INSERT sql", "INSERT INTO test7(name, surname) VALUES ($1, $2)", []interface{}{name, name + "_s"}, true},
		{"Execute a valid UPDATE sql", "UPDATE test7 SET name = $1 WHERE surname = $2", []interface{}{name + "_upd", name + "_s"}, true},
		{"Execute a valid DELETE sql", "DELETE FROM test7 WHERE name = $1", []interface{}{name + "_upd"}, true},
		{"Execute a DELETE sql with more values than placeholders", "DELETE FROM test7 WHERE name = $1", []interface{}{1, 2}, false},
	}
	for _, tc := range testValidCases {
		t.Log(tc.description)
		sc := postgres.WriteSQLExported(a, tc.sql, tc.values)
		if sc.Err() != nil && tc.pass {
			t.Errorf("pass true, got: %s", sc.Err())
		} else if sc.Err() == nil && !tc.pass {
			t.Errorf("pass false, got: %s", sc.Err())
		}
	}
}

func TestWriteSQLCtx(t *testing.T) {
	t.Parallel()
	a := testAdapter(t)
	ctx := context.Background()
	// Own unique name: see TestWriteSQL.
	name := helpers.UniqueName(t, "write_sql_ctx")
	cleanupTest7Rows(t, a, name)

	var testValidCases = []struct {
		description string
		sql         string
		values      []interface{}
		pass        bool
	}{
		{"Execute a valid INSERT sql", "INSERT INTO test7(name, surname) VALUES ($1, $2)", []interface{}{name, name + "_s"}, true},
		{"Execute a valid UPDATE sql", "UPDATE test7 SET name = $1 WHERE surname = $2", []interface{}{name + "_upd", name + "_s"}, true},
		{"Execute a valid DELETE sql", "DELETE FROM test7 WHERE name = $1", []interface{}{name + "_upd"}, true},
		{"Execute a DELETE sql with more values than placeholders", "DELETE FROM test7 WHERE name = $1", []interface{}{1, 2}, false},
	}
	for _, tc := range testValidCases {
		t.Log(tc.description)
		sc := postgres.WriteSQLCtxExported(ctx, a, tc.sql, tc.values)
		if sc.Err() != nil && tc.pass {
			t.Errorf("pass true, got: %s", sc.Err())
		} else if sc.Err() == nil && !tc.pass {
			t.Errorf("pass false, got: %s", sc.Err())
		}
	}
}

func TestExecuteScripts(t *testing.T) {
	t.Parallel()
	testCfg := setupTestDB(t)
	// Own unique name: the writes below touch only this test's row.
	name := helpers.UniqueName(t, "exec_scripts")
	cleanupTest7Rows(t, testCfg.Adapter, name)
	var testCases = []struct {
		description string
		method      string
		sql         string
		values      []interface{}
		err         error
	}{
		{"Get result with GET HTTP Method", "GET", "SELECT * FROM test7 WHERE name = $1", []interface{}{name}, nil},
		{"Get result with POST HTTP Method", "POST", "INSERT INTO test7 (name, surname) VALUES ($1, $2)", []interface{}{name, name + "_s"}, nil},
		{"Get result with PUT HTTP Method", "PUT", "UPDATE test7 SET name = $1 WHERE surname = $2", []interface{}{name + "_put", name + "_s"}, nil},
		{"Get result with PATCH HTTP Method", "PATCH", "UPDATE test7 SET surname = $1 WHERE name = $2", []interface{}{name + "_patched", name + "_put"}, nil},
		{"Get result with DELETE HTTP Method", "DELETE", "DELETE FROM test7 WHERE surname = $1", []interface{}{name + "_patched"}, nil},
	}

	for _, tc := range testCases {
		t.Log(tc.description)
		sc := testCfg.Adapter.ExecuteScripts(tc.method, tc.sql, tc.values)
		if tc.err != sc.Err() {
			t.Errorf("expected no errors, but got %s", sc.Err())
		}
	}

	t.Log("Get errors with invalid HTTP Method")
	values := make([]interface{}, 0)
	sc := testCfg.Adapter.ExecuteScripts("ANY", "SELECT * FROM test7", values)
	if len(sc.Bytes()) > 0 {
		t.Errorf("expected empty result, but got %s", sc.Bytes())
	}

	if sc.Err() == nil {
		t.Errorf("expected errors, but got %s", sc.Err())
	}
}

func TestExecuteScriptsCtx(t *testing.T) {
	t.Parallel()
	testCfg := setupTestDB(t)
	ctx := context.Background()
	// Own unique name: see TestExecuteScripts.
	name := helpers.UniqueName(t, "exec_scripts_ctx")
	cleanupTest7Rows(t, testCfg.Adapter, name)

	var testCases = []struct {
		description string
		method      string
		sql         string
		values      []interface{}
		err         error
	}{
		{"Get result with GET HTTP Method", "GET", "SELECT * FROM test7 WHERE name = $1", []interface{}{name}, nil},
		{"Get result with POST HTTP Method", "POST", "INSERT INTO test7 (name, surname) VALUES ($1, $2)", []interface{}{name, name + "_s"}, nil},
		{"Get result with PUT HTTP Method", "PUT", "UPDATE test7 SET name = $1 WHERE surname = $2", []interface{}{name + "_put", name + "_s"}, nil},
		{"Get result with PATCH HTTP Method", "PATCH", "UPDATE test7 SET surname = $1 WHERE name = $2", []interface{}{name + "_patched", name + "_put"}, nil},
		{"Get result with DELETE HTTP Method", "DELETE", "DELETE FROM test7 WHERE surname = $1", []interface{}{name + "_patched"}, nil},
	}

	for _, tc := range testCases {
		t.Log(tc.description)
		sc := testCfg.Adapter.ExecuteScriptsCtx(ctx, tc.method, tc.sql, tc.values)
		if tc.err != sc.Err() {
			t.Errorf("expected no errors, but got %s", sc.Err())
		}
	}

	t.Log("Get errors with invalid HTTP Method")
	values := make([]interface{}, 0)
	sc := testCfg.Adapter.ExecuteScriptsCtx(ctx, "ANY", "SELECT * FROM test7", values)
	if len(sc.Bytes()) > 0 {
		t.Errorf("expected empty result, but got %s", sc.Bytes())
	}

	if sc.Err() == nil {
		t.Errorf("expected errors, but got %s", sc.Err())
	}
}

func TestParseFuncLimitOffset(t *testing.T) {
	t.Parallel()
	testCfg := setupTestDB(t)
	templateData := map[string]interface{}{}

	scriptPath := filepath.Join(testCfg.QueriesPath, "fulltable", "%s")

	t.Log("Parse script with limitoffset file")
	sql, _, err := testCfg.Adapter.ParseScript(fmt.Sprintf(scriptPath, "limitoffset.read.sql"), templateData)
	if err != nil {
		t.Errorf("expected no error, but got: %v", err)
	}

	if sql != "SELECT * FROM test7 LIMIT 10 OFFSET 0\n" {
		t.Errorf("SQL unexpected, got: %s", sql)
	}
}
