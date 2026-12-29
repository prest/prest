package sqlgen

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestParseInsertRoundTrip(t *testing.T) {
	t.Parallel()
	b := testBuilder()

	for _, tc := range []struct {
		name, table, names, placeholders string
		want                             Insert
	}{
		{"single insert spacing", "items", `"a", "b"`, "(?,?)", Insert{`"main"."items"`, []string{`"a"`, `"b"`}}},
		{"batch spacing", "items", `"a","b"`, "(?,DEFAULT),(?,?)", Insert{`"main"."items"`, []string{`"a"`, `"b"`}}},
		{"hyphen and accents", "caf\u00e9-items", `"a"`, "(?)", Insert{`"main"."` + "caf\u00e9-items" + `"`, []string{`"a"`}}},
		{"keywords", "values", `"values","into"`, "(?,?)", Insert{`"main"."values"`, []string{`"values"`, `"into"`}}},
		{"digits first", "2024", `"_"`, "(?)", Insert{`"main"."2024"`, []string{`"_"`}}},
		{"quoted delimiters", "t", `"a"") VALUES(""","b,c"`, "(?,?)", Insert{`"main"."t"`, []string{`"a"") VALUES("""`, `"b,c"`}}},
		{"no columns", "items", "", "(),()", Insert{`"main"."items"`, nil}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := ParseInsert(b.InsertSQL("shop", "main", tc.table, tc.names, tc.placeholders))
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
		})
	}
}

func TestParseInsertRefusesOtherSQL(t *testing.T) {
	t.Parallel()
	for _, query := range []string{
		"",
		`SELECT 1`,
		`insert into "main"."t"("a") VALUES(?)`,
		`INSERT INTO main.t("a") VALUES(?)`,
		`INSERT INTO "main"."t`,
		`INSERT INTO "main"."t"`,
		`INSERT INTO "main".`,
		`INSERT INTO "main"."t"("a"`,
		`INSERT INTO "main"."t"("a",) VALUES(?)`,
		`INSERT INTO "main"."t"(a) VALUES(?)`,
		`INSERT INTO "main"."t"("a" "b") VALUES(?)`,
		`INSERT INTO "main"."t"("a") SELECT 1`,
		`INSERT INTO "main"."t"("a"); DROP TABLE x; VALUES(?)`,
	} {
		_, err := ParseInsert(query)
		require.ErrorIs(t, err, errNotInsert, query)
	}
}

func TestInsertRow(t *testing.T) {
	t.Parallel()
	ins := Insert{Table: `"main"."t"`, Columns: []string{`"a"`, `"b"`, `"c"`}}

	for _, tc := range []struct {
		name    string
		present []bool
		want    string
	}{
		{"all", []bool{true, true, true}, `INSERT INTO "main"."t"("a","b","c") VALUES(?,?,?) RETURNING *`},
		{"some", []bool{true, false, true}, `INSERT INTO "main"."t"("a","c") VALUES(?,?) RETURNING *`},
		{"none", []bool{false, false, false}, `INSERT INTO "main"."t" DEFAULT VALUES RETURNING *`},
		{"missing flags are absent", []bool{true}, `INSERT INTO "main"."t"("a") VALUES(?) RETURNING *`},
		{"nil", nil, `INSERT INTO "main"."t" DEFAULT VALUES RETURNING *`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tc.want, ins.Row(tc.present))
		})
	}
}
