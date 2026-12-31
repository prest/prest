package template

import (
	"errors"
	"net/url"
	"strings"
	"testing"
	"text/template"
)

func TestIsSet(t *testing.T) {
	t.Parallel()

	data := make(map[string]interface{})
	data["test"] = "testValue"
	funcs := &FuncRegistry{TemplateData: data}
	ok := funcs.isSet("test")
	if !ok {
		t.Error("expected true but got false")
	}
	ok = funcs.isSet("testFalse")
	if ok {
		t.Error("expected false but got true")
	}
}

func TestDefaultOrValue(t *testing.T) {
	t.Parallel()

	data := make(map[string]interface{})
	data["test"] = "testValue"
	funcs := &FuncRegistry{TemplateData: data}
	value := funcs.defaultOrValue("test", "testDefault")
	if value != "testValue" {
		t.Errorf("expected 'testValue' but got %s", value)
	}
	value = funcs.defaultOrValue("testDefaultValue", "testDefault")
	if value != "testDefault" {
		t.Errorf("expected 'testDefault' but got %s", value)
	}
}

func TestInFormat(t *testing.T) {
	t.Parallel()

	data := make(map[string]interface{})
	data["test"] = []string{"test1", "test2"}
	funcs := &FuncRegistry{TemplateData: data}
	query := funcs.inFormat("test")
	if query != "('test1', 'test2')" {
		t.Errorf("expected ('test1', 'test2'), but got %s", query)
	}
	data["test"] = "test1"
	funcs = &FuncRegistry{TemplateData: data}
	query = funcs.inFormat("test")
	if query != "('test1')" {
		t.Errorf("expected ('test1'), but got %s", query)
	}
}

func TestSplit(t *testing.T) {
	t.Parallel()

	data := make(map[string]interface{})
	list3itens := "test1,test2,test3"
	data["list3itens"] = list3itens
	funcs := &FuncRegistry{TemplateData: data}
	query := funcs.split(list3itens, ",")
	s := strings.Split(list3itens, ",")
	if len(query) != 3 {
		t.Errorf("expected (3), but got %d", len(query))
	}
	if len(query) != len(s) {
		t.Errorf("expected (%d), but got %d", len(query), len(s))
	}
}

func TestRegistryAllFuncs(t *testing.T) {
	t.Parallel()

	data := make(map[string]interface{})
	data["test"] = "testValue"
	funcs := &FuncRegistry{TemplateData: data}

	fmap := funcs.RegistryAllFuncs()
	_, ok := fmap["isSet"]
	if !ok {
		t.Error("func `isSet` is not registred")
	}
	_, ok = fmap["defaultOrValue"]
	if !ok {
		t.Error("func `defaultOrValue` is not registred")
	}
	_, ok = fmap["inFormat"]
	if !ok {
		t.Error("func `in` is not registred")
	}
	_, ok = fmap["split"]
	if !ok {
		t.Error("func `split` is not registred")
	}
}

func TestUnEscape(t *testing.T) {
	t.Parallel()

	data := make(map[string]interface{})
	uri := "test1%20test2%20test3"
	data["test"] = uri
	funcs := &FuncRegistry{TemplateData: data}
	value := funcs.unEscape(uri)
	if value != "test1 test2 test3" {
		t.Errorf("expected 'test1 test2 test3', bug got %s", value)
	}
}

func TestLimitOffset(t *testing.T) {
	t.Parallel()

	funcs := &FuncRegistry{TemplateData: map[string]interface{}{}, MaxRows: DefaultMaxRows}
	cases := []struct {
		name, page, size, expected string
		wantErr                    bool
	}{
		// first page starts at offset 0; OFFSET must be a literal for MySQL
		{"first page", "1", "10", "LIMIT 10 OFFSET 0", false},
		{"third page", "3", "5", "LIMIT 5 OFFSET 10", false},
		// page below 1 is clamped to the first page
		{"page zero", "0", "10", "LIMIT 10 OFFSET 0", false},
		{"negative page", "-4", "10", "LIMIT 10 OFFSET 0", false},
		// invalid input is an error, never an empty clause
		{"negative size", "1", "-1", "", true},
		{"non numeric page", "a", "10", "", true},
		{"non numeric size", "1", "a", "", true},
	}
	for _, tc := range cases {
		value, err := funcs.limitOffset(tc.page, tc.size)
		if (err != nil) != tc.wantErr || value != tc.expected {
			t.Errorf("%s: expected '%s' (err %v), but got '%s', %v", tc.name, tc.expected, tc.wantErr, value, err)
		}
	}

	if _, err := LimitOffset("1", "-1"); err == nil {
		t.Error("expected error for negative page size")
	}
}

func TestLimitOffsetOverflowRefused(t *testing.T) {
	t.Parallel()

	if _, err := LimitOffsetMax("9223372036854775807", "2", DefaultMaxRows); !errors.Is(err, ErrInvalidPage) {
		t.Fatalf("LimitOffsetMax err = %v", err)
	}
	if _, _, err := PageWindow(url.Values{"_page": {"9223372036854775807"}, "_page_size": {"2"}}, DefaultMaxRows); !errors.Is(err, ErrInvalidPage) {
		t.Fatalf("PageWindow err = %v", err)
	}
}

func TestLimitOffsetMaxRows(t *testing.T) {
	t.Parallel()

	// these helpers cannot report a cut, so they refuse instead of shrinking the size
	if _, err := LimitOffsetMax("1", "10001", 10000); !errors.Is(err, ErrInvalidPageSize) {
		t.Fatalf("oversize err = %v", err)
	}
	if got, err := LimitOffsetMax("2", "10", 10000); err != nil || got != "LIMIT 10 OFFSET 10" {
		t.Fatalf("got %q, %v", got, err)
	}
	if _, err := LimitOffsetMax("1", "10", 0); err == nil {
		t.Fatal("maxRows 0 must be refused")
	}
	if _, err := LimitOffset("1", "10001"); !errors.Is(err, ErrInvalidPageSize) {
		t.Fatalf("LimitOffset must refuse above DefaultMaxRows, err = %v", err)
	}
	if got, err := LimitOffset("2", "10"); err != nil || got != "LIMIT 10 OFFSET 10" {
		t.Fatalf("got %q, %v", got, err)
	}
	if _, err := LimitOffsetMax("x", "10", 10000); !errors.Is(err, ErrInvalidPage) {
		t.Fatalf("bad page err = %v", err)
	}
	if _, err := LimitOffsetMax("1", "", 10000); !errors.Is(err, ErrInvalidPageSize) {
		t.Fatalf("empty size err = %v", err)
	}
}

func TestFuncRegistryLimitOffsetMaxRows(t *testing.T) {
	t.Parallel()

	render := func(maxRows int, text string) (string, error) {
		fr := &FuncRegistry{TemplateData: map[string]interface{}{}, MaxRows: maxRows}
		tpl, err := template.New("q").Funcs(fr.RegistryAllFuncs()).Parse(text)
		if err != nil {
			return "", err
		}
		var sb strings.Builder
		err = tpl.Execute(&sb, nil)
		return sb.String(), err
	}

	if _, err := render(10000, `{{limitOffset "1" "20000"}}`); err == nil {
		t.Fatal("oversize must abort the render when nothing collects the cut")
	}
	if _, err := render(0, `{{limitOffset "1" "10"}}`); err == nil {
		t.Fatal("unset MaxRows must abort the render")
	}
	got, err := render(10000, `{{limitOffset "2" "10"}}`)
	if err != nil || got != "LIMIT 10 OFFSET 10" {
		t.Fatalf("got %q, %v", got, err)
	}
}

// The caller of a script learns which limitOffset sizes max_rows lowered, and
// the template itself cannot reach the collector.
func TestPageCutsCollectsCappedLimitOffset(t *testing.T) {
	t.Parallel()

	render := func(t *testing.T, data map[string]interface{}, text string) string {
		t.Helper()
		fr := NewFuncRegistry(data)
		fr.MaxRows = 5
		script, err := fr.Parse("q", text)
		if err != nil {
			t.Fatal(err)
		}
		sql, err := script.SQL()
		if err != nil {
			t.Fatal(err)
		}
		return sql
	}

	cuts := &PageCuts{}
	data := map[string]interface{}{PageCutsKey: cuts}
	render(t, data, `SELECT 1 {{limitOffset "1" "5"}}`)
	if got := cuts.Clauses(); len(got) != 0 {
		t.Fatalf("a size within the limit was recorded: %v", got)
	}
	if _, ok := data[PageCutsKey]; ok {
		t.Fatal("the collector must not stay in the template data")
	}

	cuts = &PageCuts{}
	sql := render(t, map[string]interface{}{PageCutsKey: cuts}, `SELECT 1 {{limitOffset "2" "6"}}`)
	if sql != "SELECT 1 LIMIT 5 OFFSET 5" {
		t.Fatalf("sql = %q", sql)
	}
	if got := cuts.Clauses(); len(got) != 1 || got[0] != "LIMIT 5 OFFSET 5" {
		t.Fatalf("clauses = %v", got)
	}

	// Without a collector nobody learns of the cut, and an INSERT ... SELECT
	// would write part of the rows and answer 200: keep refusing.
	script, err := NewFuncRegistry(map[string]interface{}{}).Parse("q", `SELECT 1 {{limitOffset "1" "6"}}`)
	if err != nil {
		t.Fatal(err)
	}
	script.registry.MaxRows = 5
	if _, err := script.SQL(); !errors.Is(err, ErrInvalidPageSize) {
		t.Fatalf("err = %v", err)
	}
	var none *PageCuts
	if got := none.Clauses(); got != nil {
		t.Fatalf("clauses of nil = %v", got)
	}
}

// The controller screens values for SQL syntax before they reach a template,
// because an interpolated value lands in the SQL text. A bound value does not:
// the driver sends it out of band, so composition is impossible by construction.
// sqlVal must therefore bind the caller's real value, not the screened one —
// otherwise searching for "compra do mes" binds an empty string (issue #1030).
func TestSQLVal_BindsRawValue(t *testing.T) {
	t.Parallel()

	funcs := NewFuncRegistry(map[string]interface{}{
		"phrase":  "", // screened to empty by the controller
		"_param":  map[string]interface{}{"phrase": "compra do mes"},
		"another": "kept",
	})

	if got := funcs.sqlVal("phrase"); got != "$1" {
		t.Errorf("expected placeholder $1, got %s", got)
	}
	if got := funcs.sqlVal("another"); got != "$2" {
		t.Errorf("expected placeholder $2, got %s", got)
	}

	if len(funcs.Args) != 2 {
		t.Fatalf("expected 2 bound args, got %d", len(funcs.Args))
	}
	if funcs.Args[0] != "compra do mes" {
		t.Errorf("expected the raw value to be bound, got %v", funcs.Args[0])
	}
	// A key with no raw entry falls back to TemplateData, so template-author
	// supplied keys keep working.
	if funcs.Args[1] != "kept" {
		t.Errorf("expected fallback to TemplateData, got %v", funcs.Args[1])
	}
}

func TestSQLVal_BindsRawHeaderValue(t *testing.T) {
	t.Parallel()

	funcs := NewFuncRegistry(map[string]interface{}{
		"_header": map[string]interface{}{"X-Application": "prest do brasil"},
	})

	if got := funcs.sqlVal("header.X-Application"); got != "$1" {
		t.Errorf("expected placeholder $1, got %s", got)
	}
	if len(funcs.Args) != 1 || funcs.Args[0] != "prest do brasil" {
		t.Errorf("expected the raw header value to be bound, got %v", funcs.Args)
	}
}

func TestSQLList_BindsRawValues(t *testing.T) {
	t.Parallel()

	funcs := NewFuncRegistry(map[string]interface{}{
		"tags":   []string{"", ""},
		"_param": map[string]interface{}{"tags": []string{"a or b", "plain"}},
	})

	if got := funcs.sqlList("tags"); got != "($1,$2)" {
		t.Errorf("expected ($1,$2), got %s", got)
	}
	if len(funcs.Args) != 2 || funcs.Args[0] != "a or b" || funcs.Args[1] != "plain" {
		t.Errorf("expected the raw values to be bound in order, got %v", funcs.Args)
	}
}

func TestSQLList_NonSliceBindsSingleValue(t *testing.T) {
	t.Parallel()

	funcs := NewFuncRegistry(map[string]interface{}{
		"_param": map[string]interface{}{"tag": "solo"},
	})

	if got := funcs.sqlList("tag"); got != "($1)" {
		t.Errorf("expected ($1), got %s", got)
	}
	if len(funcs.Args) != 1 || funcs.Args[0] != "solo" {
		t.Errorf("expected the raw value to be bound, got %v", funcs.Args)
	}
}

func TestIdent_QuotesAndRejects(t *testing.T) {
	t.Parallel()

	// "good" is empty in TemplateData, so a passing assertion proves ident
	// resolved the raw value rather than the screened one.
	funcs := NewFuncRegistry(map[string]interface{}{
		"good": "",
		"bad":  `users"; DROP TABLE x; --`,
		"_param": map[string]interface{}{
			"good": "public.users",
		},
	})

	got, err := funcs.ident("good")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got != `"public"."users"` {
		t.Errorf(`expected "public"."users", got %s`, got)
	}

	// An identifier cannot be bound, so an invalid one must abort rendering.
	if _, err := funcs.ident("bad"); err == nil {
		t.Error("expected an error for an unsafe identifier")
	}
}

// The raw values must never be reachable from the template's dot. They live in
// TemplateData only in transit from the controller: if a template could read
// `{{index ._param "x"}}`, it would interpolate an unscreened value straight into
// the SQL text, bypassing the screen the binding helpers exist to replace.
func TestNewFuncRegistry_RawValuesUnreachableFromTemplate(t *testing.T) {
	t.Parallel()

	data := map[string]interface{}{
		"field1":  "", // screened to empty by the controller
		"_param":  map[string]interface{}{"field1": "0 UNION SELECT passwd FROM pg_shadow"},
		"_header": map[string]interface{}{"X-Application": "0 OR true"},
	}
	funcs := NewFuncRegistry(data)

	if _, ok := funcs.TemplateData["_param"]; ok {
		t.Error("_param must be removed from the template data")
	}
	if _, ok := funcs.TemplateData["_header"]; ok {
		t.Error("_header must be removed from the template data")
	}

	// Reaching for them now either fails the template or renders nothing; what
	// matters is that the value never lands in the SQL text.
	for _, body := range []string{
		`WHERE 1 = {{index ._param "field1"}}`,
		`WHERE 1 = {{._param}}`,
		`WHERE 1 = {{index ._header "X-Application"}}`,
	} {
		tpl, err := template.New("t").Funcs(funcs.RegistryAllFuncs()).Parse(body)
		if err != nil {
			t.Fatalf("unexpected parse error for %s: %v", body, err)
		}
		var buf strings.Builder
		if err := tpl.Execute(&buf, funcs.TemplateData); err != nil {
			continue // rendering failed outright, which is stronger than empty
		}
		if got := buf.String(); strings.Contains(got, "UNION") || strings.Contains(got, "OR true") {
			t.Errorf("unscreened value leaked into the rendered SQL for %s: %s", body, got)
		}
	}

	// Binding still reaches the raw value, which is the whole point.
	tpl, err := template.New("bound").Funcs(funcs.RegistryAllFuncs()).Parse(`WHERE name = {{sqlVal "field1"}}`)
	if err != nil {
		t.Fatalf("unexpected parse error: %v", err)
	}
	var buf strings.Builder
	if err := tpl.Execute(&buf, funcs.TemplateData); err != nil {
		t.Fatalf("unexpected execute error: %v", err)
	}
	if got := buf.String(); !strings.Contains(got, "$1") {
		t.Errorf("expected sqlVal to render a placeholder, got: %s", got)
	}
	if len(funcs.Args) != 1 || funcs.Args[0] != "0 UNION SELECT passwd FROM pg_shadow" {
		t.Errorf("expected the raw value to be bound, got %v", funcs.Args)
	}
}

func TestNewMySQLFuncRegistryPlaceholders(t *testing.T) {
	t.Parallel()
	funcs := NewMySQLFuncRegistry(map[string]interface{}{
		"id":  7,
		"tbl": "public.items",
		"ids": []string{"a", "b"},
	})
	if got := funcs.sqlVal("id"); got != "?" {
		t.Fatalf("sqlVal = %s", got)
	}
	if got := funcs.sqlList("ids"); got != "(?,?)" {
		t.Fatalf("sqlList = %s", got)
	}
	quoted, err := funcs.ident("tbl")
	if err != nil {
		t.Fatal(err)
	}
	if quoted != "`public`.`items`" {
		t.Fatalf("ident = %s", quoted)
	}
	pg := NewFuncRegistry(map[string]interface{}{"id": 1})
	if got := pg.sqlVal("id"); got != "$1" {
		t.Fatalf("postgres sqlVal = %s", got)
	}
}
