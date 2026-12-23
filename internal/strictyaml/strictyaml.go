// Package strictyaml holds the options that every YAML file yp reads is
// decoded with.
package strictyaml

import (
	"github.com/goccy/go-yaml"
	"github.com/goccy/go-yaml/ast"
	"github.com/goccy/go-yaml/parser"
)

// Options makes unknown and repeated keys errors, and gives string fields
// their values as written. Left to itself the decoder reads an unquoted 1.10
// as a number and stores "1.1", and a mode of 0640 as "416".
func Options() []yaml.DecodeOption {
	return []yaml.DecodeOption{yaml.Strict(), yaml.CustomUnmarshaler(text)}
}

func text(s *string, b []byte) error {
	f, err := parser.ParseBytes(b, 0)
	if err != nil {
		return err
	}
	if len(f.Docs) == 1 {
		body := f.Docs[0].Body
		if t, ok := body.(*ast.TagNode); ok {
			body = t.Value
		}
		switch n := body.(type) {
		case *ast.IntegerNode, *ast.FloatNode, *ast.BoolNode, *ast.InfinityNode, *ast.NanNode:
			*s = n.GetToken().Value
			return nil
		}
	}
	return yaml.Unmarshal(b, s)
}
