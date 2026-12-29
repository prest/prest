package acl

import (
	"slices"
	"strings"

	"github.com/prest/prest/v2/internal/ident"
	"github.com/prest/prest/v2/internal/reqcols"
)

type scopedTable struct {
	schema string
	name   string
	fields []string
}

func (t scopedTable) allows(column string) bool {
	return slices.Contains(t.fields, "*") || slices.Contains(t.fields, column)
}

func (t scopedTable) permitted(selected []string) []string {
	if slices.Contains(t.fields, "*") {
		return orAll(selected)
	}
	if len(selected) == 0 {
		return t.fields
	}
	var fields []string
	for _, field := range selected {
		if t.allows(columnOf(field)) {
			fields = append(fields, field)
		}
	}
	return fields
}

func (t scopedTable) all() []string {
	if slices.Contains(t.fields, "*") {
		return []string{t.name + ".*"}
	}
	fields := make([]string, len(t.fields))
	for i, field := range t.fields {
		fields[i] = t.qualify(field)
	}
	return fields
}

func (t scopedTable) qualify(field string) string {
	if strings.Contains(field, ".") || !ident.IsValid(field) || !ident.IsValid(t.name) {
		return field
	}
	return t.name + "." + field
}

func joinedFields(tables []scopedTable, selected []string) []string {
	if len(selected) == 0 {
		selected = []string{"*"}
	}
	var fields []string
	for _, field := range selected {
		if field == "*" {
			for _, table := range tables {
				fields = append(fields, table.all()...)
			}
			continue
		}
		if permitted, ok := joinedField(tables, field); ok {
			fields = append(fields, permitted)
		}
	}
	return fields
}

func joinedField(tables []scopedTable, field string) (string, bool) {
	column := columnOf(field)
	dot := strings.LastIndexByte(column, '.')
	if dot < 0 {
		return tables[0].qualify(field), tables[0].allows(column)
	}
	qualifier, name := column[:dot], column[dot+1:]
	for _, table := range tables {
		if qualifier == table.name || qualifier == table.schema+"."+table.name {
			return field, table.allows(name)
		}
	}
	return "", false
}

func columnOf(field string) string {
	if column := reqcols.AggregateColumn(field); column != "" {
		return column
	}
	return field
}
