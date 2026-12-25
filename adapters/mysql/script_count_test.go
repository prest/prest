package mysql

import (
	"context"
	"fmt"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/go-sql-driver/mysql"
	pctx "github.com/prest/prest/v2/context"
	"github.com/stretchr/testify/require"
)

// TestMySQLScriptWriteStripsLeadingHints: SQL_CALC_FOUND_ROWS,
// SQL_BUFFER_RESULT and HIGH_PRIORITY make MySQL refuse a SELECT as a derived
// table (1234). They change no result of a single pooled statement, so they are
// removed from a leading SELECT's option list and the statement is counted in
// the database, with no Exec. The other options keep their order.
func TestMySQLScriptWriteStripsLeadingHints(t *testing.T) {
	dbCtx := context.WithValue(context.Background(), pctx.DBNameKey, "shop")

	cases := []struct {
		description string
		script      string
		counted     string
	}{
		{"SQL_CALC_FOUND_ROWS is removed before the count wrap",
			"SELECT SQL_CALC_FOUND_ROWS * FROM big",
			"SELECT * FROM big"},
		{"the other options stay, in order, after a leading comment",
			"/* c */ select distinct SQL_BUFFER_RESULT HIGH_PRIORITY straight_join a FROM t",
			"/* c */ select distinct straight_join a FROM t"},
		{"the terminator is trimmed and the hint removed",
			"SELECT HIGH_PRIORITY id FROM big;",
			"SELECT id FROM big"},
	}
	for _, tc := range cases {
		t.Run(tc.description, func(t *testing.T) {
			a, mock := withMock(t)
			expectGuardedQuery(mock, scriptCount(tc.counted, "")).
				WillReturnRows(scriptCountRows(5000))

			sc := a.ExecuteScriptsCtx(dbCtx, "POST", tc.script, nil)
			require.NoError(t, sc.Err())
			require.JSONEq(t, `{"rows_affected":0}`, string(sc.Bytes()))
			require.NoError(t, mock.ExpectationsWereMet())
		})
	}

	t.Run("a stripped wrap that still cannot nest falls back, and SELECT is refused there", func(t *testing.T) {
		a, mock := withMock(t)
		const script = "SELECT HIGH_PRIORITY n INTO OUTFILE '/tmp/x' FROM t"
		expectGuardedQuery(mock, scriptCount("SELECT n INTO OUTFILE '/tmp/x' FROM t", "")).
			WillReturnError(&mysql.MySQLError{Number: 3954, Message: "misplaced INTO clause"})

		sc := a.ExecuteScriptsCtx(dbCtx, "POST", script, nil)
		require.ErrorIs(t, sc.Err(), errUncountedWriteRows)
		require.NoError(t, mock.ExpectationsWereMet())
	})
}

// fallbackTrigger is how a script reaches the write fallback: the bare guard
// prepare fails, or the guard passes and the count wrap fails with an error
// that means "cannot nest".
type fallbackTrigger struct {
	guardFails bool
	number     uint16
}

var (
	guardSyntax     = fallbackTrigger{guardFails: true, number: 1064}
	guardUnprepared = fallbackTrigger{guardFails: true, number: 1295}
	countHint       = fallbackTrigger{number: 1234}
	countSyntax     = fallbackTrigger{number: 1064}
	countInto       = fallbackTrigger{number: 3954}
)

func (f fallbackTrigger) expect(mock sqlmock.Sqlmock, script string) {
	err := &mysql.MySQLError{Number: f.number, Message: "cannot nest"}
	if f.guardFails {
		mock.ExpectPrepare(script).WillReturnError(err)
		return
	}
	expectGuardedQuery(mock, scriptCount(script, "")).WillReturnError(err)
}

// TestMySQLScriptFallbackRefusesUnknownStatements: when a write script cannot
// be counted in the database, Exec runs only for a leading keyword on the MySQL
// allowlist of statements that do not return rows. The keyword is read after
// whitespace, # and "-- " comments and plain block comments; a leading
// executable comment, optimizer hint or parenthesis is refused, because MySQL
// runs that text as SQL. Refused statements never reach Exec.
func TestMySQLScriptFallbackRefusesUnknownStatements(t *testing.T) {
	dbCtx := context.WithValue(context.Background(), pctx.DBNameKey, "shop")

	refused := []struct {
		script  string
		trigger fallbackTrigger
	}{
		{"SELECT /*!40001 SQL_CALC_FOUND_ROWS */ * FROM big", countHint},
		{"(SELECT SQL_CALC_FOUND_ROWS * FROM big)", countHint},
		{"/*!40001 SELECT */ 1", countSyntax},
		{"/*+ BKA(t) */ SELECT 1", guardSyntax},
		{"/*M!100000 SELECT */ 1", countSyntax},
		{"HANDLER big READ FIRST", guardUnprepared},
		{"EXECUTE s", guardUnprepared},
		{"PREPARE s FROM 'SELECT 1'", guardUnprepared},
		{"SHOW TABLES", countSyntax},
		{"EXPLAIN SELECT 1", countSyntax},
		{"DESCRIBE big", countSyntax},
		{"DESC big", countSyntax},
		{"CHECK TABLE big", countSyntax},
		{"CHECKSUM TABLE big", countSyntax},
		{"ANALYZE TABLE big", countSyntax},
		{"OPTIMIZE TABLE big", countSyntax},
		{"REPAIR TABLE big", countSyntax},
		{"WITH c AS (SELECT 1) UPDATE big SET v = 1", countSyntax},
		{"TABLE big", countHint},
		{"VALUES ROW(1)", countHint},
		{"SELECT * FROM big INTO @a", countInto},
		{"BEGIN", guardUnprepared},
		{"USE shop", guardUnprepared},
		{"FLUSH TABLES", countSyntax},
		{"KILL 1", countSyntax},
		{"RESET QUERY CACHE", countSyntax},
		{"INSTALL PLUGIN p SONAME 'x'", countSyntax},
		// LOAD INDEX INTO CACHE returns one row per listed table; only LOAD DATA
		// and LOAD XML are rowless.
		{"LOAD INDEX INTO CACHE big, t2", guardUnprepared},
		{"load /* c */ index into cache big", guardUnprepared},
		{"LOAD", guardUnprepared},
		// MariaDB's SET STATEMENT ... FOR <statement> returns that statement's rows.
		{"SET STATEMENT max_statement_time=1 FOR SELECT * FROM big", countSyntax},
		{"set -- c\n statement x=1 FOR SELECT 1", countSyntax},
		// MariaDB runs /*M! ... */ as SQL, so a second word hidden in one is unknown.
		{"SET /*M!100100 STATEMENT x=1 FOR*/ SELECT 1", countSyntax},
		{"LOAD /*!50000 INDEX INTO CACHE */ big", guardUnprepared},
		{"-- only a comment", guardSyntax},
		{"/* unterminated INSERT", guardSyntax},
		{"", guardSyntax},
	}
	for _, tc := range refused {
		t.Run("refused: "+tc.script, func(t *testing.T) {
			a, mock := withMock(t)
			tc.trigger.expect(mock, tc.script)

			sc := a.ExecuteScriptsCtx(dbCtx, "POST", tc.script, nil)
			require.ErrorIs(t, sc.Err(), errUncountedWriteRows)
			require.EqualError(t, sc.Err(), "write script returns rows that cannot be counted")
			require.NoError(t, mock.ExpectationsWereMet())
		})
	}

	allowed := []struct {
		script  string
		trigger fallbackTrigger
		rows    int64
	}{
		{"INSERT INTO big (id) VALUES (1)", countSyntax, 1},
		{"# c\nUPDATE big SET v = 1", countSyntax, 4},
		{"-- c\nDELETE FROM big", countSyntax, 9},
		{"REPLACE INTO big (id) VALUES (1)", countSyntax, 2},
		{"LOAD DATA INFILE '/tmp/x' INTO TABLE big", guardUnprepared, 3},
		{"load /* c */ xml INFILE '/tmp/x' INTO TABLE big", guardUnprepared, 2},
		{"SET @a = 1", countSyntax, 0},
		{"SET statement_var = 1", countSyntax, 0},
		{"SET PERSIST max_connections = 10", countSyntax, 0},
		{"DO 1", countSyntax, 0},
		{"CALL p()", countSyntax, 0},
		{"CREATE TABLE z (i int)", countSyntax, 0},
		{"ALTER TABLE big ADD COLUMN w int", countSyntax, 0},
		{"DROP TABLE z", countSyntax, 0},
		{"RENAME TABLE z TO y", countSyntax, 0},
		{"TRUNCATE big", countSyntax, 0},
		{"GRANT SELECT ON shop.* TO u", countSyntax, 0},
		{"REVOKE SELECT ON shop.* FROM u", countSyntax, 0},
		{"LOCK TABLES big READ", guardUnprepared, 0},
		{"UNLOCK TABLES", guardUnprepared, 0},
		{"/* plain */ insert INTO big (id) VALUES (2)", countSyntax, 1},
	}
	for _, tc := range allowed {
		t.Run("allowed: "+tc.script, func(t *testing.T) {
			a, mock := withMock(t)
			tc.trigger.expect(mock, tc.script)
			mock.ExpectExec(tc.script).WillReturnResult(sqlmock.NewResult(0, tc.rows))

			sc := a.ExecuteScriptsCtx(dbCtx, "POST", tc.script, nil)
			require.NoError(t, sc.Err())
			require.JSONEq(t, fmt.Sprintf(`{"rows_affected":%d}`, tc.rows), string(sc.Bytes()))
			require.NoError(t, mock.ExpectationsWereMet())
		})
	}

	// MySQL ends # and -- comments only at \n, so a lone \r hides nothing: the
	// guard must read the SELECT the server runs, not the INSERT inside the
	// comment. The hint of that SELECT is stripped before the forced 1234.
	t.Run("a lone \\r inside a # comment does not end it: SELECT is refused", func(t *testing.T) {
		a, mock := withMock(t)
		const script = "# c\rINSERT\nSELECT SQL_CALC_FOUND_ROWS * FROM big"
		countHint.expect(mock, "# c\rINSERT\nSELECT * FROM big")

		sc := a.ExecuteScriptsCtx(dbCtx, "POST", script, nil)
		require.ErrorIs(t, sc.Err(), errUncountedWriteRows)
		require.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("a lone \\r inside a -- comment does not end it: SELECT is refused", func(t *testing.T) {
		a, mock := withMock(t)
		const script = "-- c\rCALL p()\nSELECT * FROM big"
		countHint.expect(mock, script)

		sc := a.ExecuteScriptsCtx(dbCtx, "POST", script, nil)
		require.ErrorIs(t, sc.Err(), errUncountedWriteRows)
		require.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("a \\r\\n line end ends a # comment: INSERT runs once", func(t *testing.T) {
		a, mock := withMock(t)
		const script = "# c\r\nINSERT INTO t VALUES (1)"
		countSyntax.expect(mock, script)
		mock.ExpectExec(script).WillReturnResult(sqlmock.NewResult(0, 1))

		sc := a.ExecuteScriptsCtx(dbCtx, "POST", script, nil)
		require.NoError(t, sc.Err())
		require.JSONEq(t, `{"rows_affected":1}`, string(sc.Bytes()))
		require.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("the keyword of the original text decides, not the stripped one", func(t *testing.T) {
		a, mock := withMock(t)
		const script = "SELECT HIGH_PRIORITY * FROM big"
		expectGuardedQuery(mock, scriptCount("SELECT * FROM big", "")).
			WillReturnError(&mysql.MySQLError{Number: 1064, Message: "cannot nest"})

		sc := a.ExecuteScriptsCtx(dbCtx, "POST", script, nil)
		require.ErrorIs(t, sc.Err(), errUncountedWriteRows)
		require.NoError(t, mock.ExpectationsWereMet())
	})
}

// TestMySQLLeadingKeyword: the scanner the fallback allowlist reads.
func TestMySQLLeadingKeyword(t *testing.T) {
	t.Parallel()

	cases := []struct {
		description string
		in          string
		want        string
	}{
		{"plain keyword, upper-cased", "insert INTO t", "INSERT"},
		{"hash comment", "# x\nupdate t", "UPDATE"},
		{"dash comment needs a space", "-- x\nDELETE FROM t", "DELETE"},
		{"a dash run that is not a comment is not skipped", "--1\nDELETE FROM t", ""},
		{"plain block comment", "/* a */ SET @a = 1", "SET"},
		{"executable comment", "/*!40001 SET */ @a = 1", ""},
		{"optimizer hint", "/*+ x */ SET @a = 1", ""},
		{"MariaDB executable comment", "/*M!100000 SET */ @a = 1", ""},
		{"leading parenthesis", "(SELECT 1)", ""},
		{"unterminated block comment", "/* SET @a = 1", ""},
		{"empty", "", ""},
		{"whitespace only", " \t\f\v\r\n", ""},
		{"keyword followed by punctuation", "DO(1)", "DO"},
	}
	for _, tc := range cases {
		t.Run(tc.description, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tc.want, leadingKeyword(tc.in))
		})
	}
}

// TestMySQLLeadingKeywordLexesLikeServer pins the gap scanner to MySQL 8
// sql_lex.cc: whitespace is my_isspace (space, \t, \n, \v, \f, \r); # and --
// comments end only at \n or at the end of the text; -- starts a comment only
// before a space or control byte (0x00-0x20, 0x7F) or at the end of the text;
// a plain block comment does not nest. A leading executable comment, optimizer
// hint or parenthesis is refused, and so is a NUL byte anywhere before the
// keyword (the server's NUL handling is not pinned, so the guard fails closed).
// "" means no keyword, which the fallback refuses.
func TestMySQLLeadingKeywordLexesLikeServer(t *testing.T) {
	t.Parallel()

	cases := []struct {
		in   string
		want string
	}{
		{"# c\rINSERT\nSELECT 1", "SELECT"},
		{"# c\r\nINSERT 1", "INSERT"},
		{"-- c\rINSERT\nSELECT 1", "SELECT"},
		{"-- c\r\nINSERT", "INSERT"},
		{"--\tc\nINSERT", "INSERT"},
		{"--\x01c\nINSERT", "INSERT"},
		{"--\x7fc\nINSERT", "INSERT"},
		{"--", ""},
		{"--x\nINSERT", ""},
		{"--\xc3\xa9\nINSERT", ""},
		{"/* a /* b */ INSERT", "INSERT"},
		{"/* a */ */ INSERT", ""},
		{"/* unterminated INSERT", ""},
		{"\v\f\r\t INSERT", "INSERT"},
		{"/*!40001 SELECT */ 1", ""},
		{"/*+ x */ INSERT", ""},
		{"/*M! x */ INSERT", ""},
		{"(SELECT 1)", ""},
		{" \x00INSERT", ""},
		{"#\n#\nupdate t", "UPDATE"},
		{"# \x00\nINSERT", ""},
		{"-- \x00\nINSERT", ""},
		{"/* \x00 */ INSERT", ""},
		{"# c", ""},
		{"/* c */", ""},
	}
	for _, tc := range cases {
		t.Run(fmt.Sprintf("%q", tc.in), func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tc.want, leadingKeyword(tc.in))
		})
	}
}

// TestMySQLCommentTailMatchesServer: the trailing-comment cut reads comments
// the way the server does. A # or -- comment runs to \n or to the end of the
// text, so a lone \r inside it is never a line end, and text after a \n is
// not part of the comment.
func TestMySQLCommentTailMatchesServer(t *testing.T) {
	t.Parallel()

	tails := []struct {
		description string
		in          string
		want        bool
	}{
		{"a # comment with a lone \\r runs to the end", " # c\r more", true},
		{"a -- comment with a lone \\r runs to the end", " -- c\r more", true},
		{"text after \\n is not part of a # comment", " # c\r\nDELETE FROM t", false},
		{"text after \\n is not part of a -- comment", " -- c\nDELETE FROM t", false},
		{"semicolons, whitespace and plain comments", " ; /* a */ ;\v# x\n-- y", true},
		{"an unterminated block comment is not a tail", " /* open", false},
		{"an executable comment is not a tail", " /*! DELETE FROM t */", false},
		{"a NUL byte inside a comment is not a tail", " # c\x00", false},
		{"a dash run that is not a comment is not a tail", " --x", false},
	}
	for _, tc := range tails {
		t.Run(tc.description, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tc.want, isCommentTail(tc.in))
		})
	}

	cuts := []struct {
		description string
		in          string
		plain       string
		cut         string
	}{
		{"a # comment holding a lone \\r is one tail",
			"INSERT 1; # c\r more", "INSERT 1; # c\r more", "INSERT 1"},
		{"a -- comment holding a lone \\r is one tail",
			"INSERT 1; -- c\r more;", "INSERT 1; -- c\r more", "INSERT 1"},
		{"a second statement after \\r\\n is kept",
			"INSERT 1; # c\r\nDELETE FROM t", "INSERT 1; # c\r\nDELETE FROM t", "INSERT 1; # c\r\nDELETE FROM t"},
	}
	for _, tc := range cuts {
		t.Run(tc.description, func(t *testing.T) {
			t.Parallel()
			plain, cut := trimTerminator(tc.in)
			require.Equal(t, tc.plain, plain)
			require.Equal(t, tc.cut, cut)
		})
	}

	strips := []struct {
		description string
		in          string
		want        string
	}{
		{"a # comment holding a lone \\r hides the SELECT, so nothing is stripped",
			"# c\rSELECT SQL_CALC_FOUND_ROWS a FROM t",
			"# c\rSELECT SQL_CALC_FOUND_ROWS a FROM t"},
		{"a -- comment holding a lone \\r hides the SELECT, so nothing is stripped",
			"-- c\rSELECT HIGH_PRIORITY a FROM t",
			"-- c\rSELECT HIGH_PRIORITY a FROM t"},
		{"the SELECT after \\n is leading and its hint is stripped",
			"# c\rx\nSELECT SQL_CALC_FOUND_ROWS a FROM t",
			"# c\rx\nSELECT a FROM t"},
		{"a NUL byte in a leading comment leaves the text unchanged",
			"/* \x00 */ SELECT HIGH_PRIORITY a FROM t",
			"/* \x00 */ SELECT HIGH_PRIORITY a FROM t"},
		{"a NUL byte in a comment between options stops the scan",
			"SELECT HIGH_PRIORITY /* \x00 */ SQL_BUFFER_RESULT a",
			"SELECT /* \x00 */ SQL_BUFFER_RESULT a"},
	}
	for _, tc := range strips {
		t.Run(tc.description, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tc.want, stripLeadingModifiers(tc.in))
		})
	}
}

// TestStripLeadingModifiers: only the option list of a leading SELECT is
// touched, and the scan stops at the first token that is not a select option,
// so a literal, a nested SELECT or an executable comment is never edited.
func TestStripLeadingModifiers(t *testing.T) {
	t.Parallel()

	cases := []struct {
		description string
		in          string
		want        string
	}{
		{"keyword inside a literal after the option span is unchanged",
			"SELECT 'SQL_CALC_FOUND_ROWS' FROM t",
			"SELECT 'SQL_CALC_FOUND_ROWS' FROM t"},
		{"a SELECT that is not leading is unchanged",
			"WITH c AS (SELECT SQL_CALC_FOUND_ROWS 1) SELECT * FROM c",
			"WITH c AS (SELECT SQL_CALC_FOUND_ROWS 1) SELECT * FROM c"},
		{"an executable comment ends the leading span",
			"/*!40001 SQL_NO_CACHE */ SELECT SQL_CALC_FOUND_ROWS a FROM t",
			"/*!40001 SQL_NO_CACHE */ SELECT SQL_CALC_FOUND_ROWS a FROM t"},
		{"an optimizer hint comment ends the leading span",
			"/*+ BKA(t) */ SELECT HIGH_PRIORITY a FROM t",
			"/*+ BKA(t) */ SELECT HIGH_PRIORITY a FROM t"},
		{"a MariaDB executable comment ends the leading span",
			"/*M!100000 x */ SELECT HIGH_PRIORITY a FROM t",
			"/*M!100000 x */ SELECT HIGH_PRIORITY a FROM t"},
		{"an option inside an executable comment after SELECT stops the scan",
			"SELECT /*! SQL_CALC_FOUND_ROWS */ HIGH_PRIORITY a FROM t",
			"SELECT /*! SQL_CALC_FOUND_ROWS */ HIGH_PRIORITY a FROM t"},
		{"SELECT HIGH_PRIORITY with nothing after it becomes SELECT",
			"SELECT HIGH_PRIORITY",
			"SELECT"},
		{"mixed case and newlines between options",
			"sElEcT\n\tsql_calc_found_rows\nDistinct\r\nSql_Buffer_Result\n  a FROM t",
			"sElEcT\nDistinct\n  a FROM t"},
		{"leading line and hash comments are skipped",
			"-- note\n# more\n  SELECT HIGH_PRIORITY a FROM t",
			"-- note\n# more\n  SELECT a FROM t"},
		{"a dash run that is not a comment is not skipped",
			"--1\nSELECT HIGH_PRIORITY a",
			"--1\nSELECT HIGH_PRIORITY a"},
		{"plain comments between options are skipped",
			"SELECT /* x */ SQL_CALC_FOUND_ROWS /* y */ ALL a FROM t",
			"SELECT /* y */ ALL a FROM t"},
		{"every listed option is kept except the three hints",
			"SELECT ALL HIGH_PRIORITY STRAIGHT_JOIN SQL_SMALL_RESULT SQL_BIG_RESULT SQL_BUFFER_RESULT SQL_NO_CACHE SQL_CALC_FOUND_ROWS DISTINCTROW a",
			"SELECT ALL STRAIGHT_JOIN SQL_SMALL_RESULT SQL_BIG_RESULT SQL_NO_CACHE DISTINCTROW a"},
		{"a word that only starts with SELECT is not SELECT",
			"SELECTED HIGH_PRIORITY",
			"SELECTED HIGH_PRIORITY"},
		{"an option followed by punctuation is still an option",
			"SELECT HIGH_PRIORITY*FROM t",
			"SELECT*FROM t"},
		{"a hint-looking prefix of an identifier is not an option",
			"SELECT HIGH_PRIORITY_x FROM t",
			"SELECT HIGH_PRIORITY_x FROM t"},
		{"an unterminated block comment leaves the text unchanged",
			"/* open SELECT HIGH_PRIORITY a",
			"/* open SELECT HIGH_PRIORITY a"},
		{"an unterminated comment between options stops the scan",
			"SELECT HIGH_PRIORITY /* open",
			"SELECT /* open"},
		{"a parenthesised SELECT is not leading",
			"(SELECT SQL_CALC_FOUND_ROWS a FROM t)",
			"(SELECT SQL_CALC_FOUND_ROWS a FROM t)"},
		{"an empty text is unchanged", "", ""},
		{"a hash comment with no newline after the options ends the scan",
			"SELECT HIGH_PRIORITY # trailing",
			"SELECT # trailing"},
		{"a text that is only a dash comment is unchanged",
			"-- only a comment",
			"-- only a comment"},
		{"a non-SELECT statement is unchanged",
			"UPDATE t SET HIGH_PRIORITY = 1",
			"UPDATE t SET HIGH_PRIORITY = 1"},
	}
	for _, tc := range cases {
		t.Run(tc.description, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tc.want, stripLeadingModifiers(tc.in))
		})
	}
}
