package strictyaml

import (
	"reflect"
	"testing"

	"github.com/goccy/go-yaml"
)

func TestStringsAsWritten(t *testing.T) {
	type doc struct {
		S    string            `yaml:"s"`
		P    *string           `yaml:"p"`
		List []string          `yaml:"list"`
		Map  map[string]string `yaml:"map"`
		Sub  []struct {
			S string `yaml:"s"`
		} `yaml:"sub"`
		N int `yaml:"n"`
	}
	for _, c := range []struct{ in, want string }{
		{"1.10", "1.10"}, {"0640", "0640"}, {"0x1F", "0x1F"}, {"1_000", "1_000"}, {"+5", "+5"},
		{"True", "True"}, {".inf", ".inf"}, {"-0.50 # note", "-0.50"}, {"'1.10'", "1.10"},
		{`"a\tb"`, "a\tb"}, {"'it''s'", "it's"}, {"a b", "a b"}, {"!!str 1.10", "1.10"},
		{"~", ""}, {`""`, ""}, {`"null"`, "null"}, {"'[x]'", "[x]"}, {"'# x'", "# x"},
	} {
		var d doc
		in := "s: " + c.in + "\nlist:\n- " + c.in + "\nmap:\n  k: " + c.in + "\nsub:\n- s: " + c.in + "\n"
		if err := yaml.UnmarshalWithOptions([]byte(in), &d, Options()...); err != nil {
			t.Errorf("%s: %v", c.in, err)
			continue
		}
		if len(d.List) != 1 || len(d.Sub) != 1 {
			t.Errorf("%s: %+v", c.in, d)
			continue
		}
		got := []string{d.S, d.List[0], d.Map["k"], d.Sub[0].S}
		if want := []string{c.want, c.want, c.want, c.want}; !reflect.DeepEqual(got, want) {
			t.Errorf("%s: got %q, want %q", c.in, got, c.want)
		}
	}
	var d doc
	in := "s: &v 1.10\np: *v\nlist: [*v, 0640]\nmap:\n  a: 007\n  b: |\n    x\n    y\nn: 0x50\n"
	if err := yaml.UnmarshalWithOptions([]byte(in), &d, Options()...); err != nil {
		t.Fatal(err)
	}
	if d.S != "1.10" || d.P == nil || *d.P != "1.10" || !reflect.DeepEqual(d.List, []string{"1.10", "0640"}) ||
		d.Map["a"] != "007" || d.Map["b"] != "x\ny\n" || d.N != 80 {
		t.Errorf("%+v %v", d, d.P)
	}
}
