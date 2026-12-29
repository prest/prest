package template

import (
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"text/template"
	"text/template/parse"
)

const (
	outputFunc  = "_prest_output"
	defaultFunc = "_prest_default"
	valueMark   = '\x00'
)

var (
	ErrUnsafeScriptValue = errors.New("script value refused")

	screenedText = regexp.MustCompile(`^[a-zA-Z0-9_.:@/\\ -]*$`)
)

type sqlText string

type Script struct {
	tpl       *template.Template
	registry  *FuncRegistry
	constants map[string]struct{}
	values    []string
	defaults  map[string]struct{}
}

func (fr *FuncRegistry) Parse(name, content string) (*Script, error) {
	if strings.ContainsRune(content, valueMark) {
		return nil, errors.New("template contains a NUL character")
	}
	s := &Script{registry: fr, constants: map[string]struct{}{}, defaults: map[string]struct{}{}}
	tpl, err := template.New(name).Funcs(s.funcs()).Parse(content)
	if err != nil {
		return nil, err
	}
	s.tpl = tpl
	for _, t := range tpl.Templates() {
		if t.Tree != nil && t.Root != nil {
			s.markOutputs(t.Root)
		}
	}
	return s, nil
}

func (s *Script) SQL() (string, error) {
	s.values = nil
	var out strings.Builder
	if err := s.tpl.Execute(&out, s.registry.TemplateData); err != nil {
		return "", err
	}
	if strings.Count(out.String(), string(valueMark)) != 2*len(s.values) {
		return "", errors.New("template output contains a NUL character")
	}
	return placeValues(out.String(), s.values, s.registry.dialect())
}

func (s *Script) funcs() template.FuncMap {
	fr := s.registry
	funcs := fr.RegistryAllFuncs()
	funcs["sqlVal"] = func(key string) sqlText { return sqlText(fr.sqlVal(key)) }
	funcs["sqlList"] = func(key string) sqlText { return sqlText(fr.sqlList(key)) }
	funcs["inFormat"] = func(key string) sqlText {
		list := fr.inFormat(key)
		if fr.mysql {
			list = escapeBackslashes(list)
		}
		return sqlText(list)
	}
	funcs["ident"] = func(key string) (sqlText, error) {
		name, err := fr.ident(key)
		return sqlText(name), err
	}
	funcs["limitOffset"] = func(page, size string) (sqlText, error) {
		clause, err := fr.limitOffset(page, size)
		return sqlText(clause), err
	}
	funcs[outputFunc] = s.output
	funcs[defaultFunc] = func(key, defaultValue string) interface{} {
		if _, ok := s.defaults[key]; !ok && fr.isSet(key) {
			return fr.TemplateData[key]
		}
		s.defaults[key] = struct{}{}
		return sqlText(fmt.Sprint(fr.defaultOrValue(key, defaultValue)))
	}
	return funcs
}

func (s *Script) output(value interface{}) string {
	switch v := value.(type) {
	case nil:
		return "<no value>"
	case sqlText:
		return string(v)
	case int, int64, float64, bool:
		return fmt.Sprint(v)
	}
	text := fmt.Sprint(value)
	if _, ok := s.constants[text]; ok {
		return text
	}
	s.values = append(s.values, text)
	return string(valueMark) + strconv.Itoa(len(s.values)-1) + string(valueMark)
}

func (s *Script) markOutputs(node parse.Node) {
	switch n := node.(type) {
	case *parse.ListNode:
		if n == nil {
			return
		}
		for _, child := range n.Nodes {
			s.markOutputs(child)
		}
	case *parse.ActionNode:
		s.collectConstants(n.Pipe)
		if len(n.Pipe.Decl) == 0 && !isLiteral(n.Pipe) {
			markDefault(n.Pipe)
			n.Pipe.Cmds = append(n.Pipe.Cmds, &parse.CommandNode{
				NodeType: parse.NodeCommand,
				Pos:      n.Pos,
				Args:     []parse.Node{parse.NewIdentifier(outputFunc).SetPos(n.Pos)},
			})
		}
	case *parse.IfNode:
		s.markBranch(&n.BranchNode)
	case *parse.RangeNode:
		s.markBranch(&n.BranchNode)
	case *parse.WithNode:
		s.markBranch(&n.BranchNode)
	case *parse.TemplateNode:
		s.collectConstants(n.Pipe)
	}
}

func (s *Script) markBranch(n *parse.BranchNode) {
	s.collectConstants(n.Pipe)
	s.markOutputs(n.List)
	s.markOutputs(n.ElseList)
}

func (s *Script) collectConstants(pipe *parse.PipeNode) {
	if pipe == nil {
		return
	}
	for _, cmd := range pipe.Cmds {
		for _, arg := range cmd.Args {
			switch a := arg.(type) {
			case *parse.StringNode:
				if !screenedText.MatchString(a.Text) {
					s.constants[a.Text] = struct{}{}
				}
			case *parse.PipeNode:
				s.collectConstants(a)
			}
		}
	}
}

func isLiteral(pipe *parse.PipeNode) bool {
	if len(pipe.Cmds) != 1 || len(pipe.Cmds[0].Args) != 1 {
		return false
	}
	_, ok := pipe.Cmds[0].Args[0].(*parse.StringNode)
	return ok
}

func markDefault(pipe *parse.PipeNode) {
	if len(pipe.Cmds) != 1 || len(pipe.Cmds[0].Args) != 3 {
		return
	}
	args := pipe.Cmds[0].Args
	id, isFunc := args[0].(*parse.IdentifierNode)
	_, literal := args[2].(*parse.StringNode)
	if isFunc && literal && id.Ident == "defaultOrValue" {
		args[0] = parse.NewIdentifier(defaultFunc).SetPos(id.Pos)
	}
}

func escapeBackslashes(s string) string {
	return strings.ReplaceAll(s, `\`, `\\`)
}
