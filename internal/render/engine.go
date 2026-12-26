// Package render builds notification titles and messages, either from the
// default wording or from Jinja2 templates.
package render

import (
	"errors"
	"fmt"
	"html"
	"math"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"unicode"

	minijinja "github.com/mitsuhiko/minijinja/minijinja-go/v3"
	"github.com/mitsuhiko/minijinja/minijinja-go/v3/value"
)

var engine = sync.OnceValue(func() *minijinja.Environment {
	env := minijinja.NewEnvironment()
	env.SetUndefinedBehavior(minijinja.UndefinedChainable)
	env.SetFormatter(func(_ *minijinja.State, v value.Value, escape func(string) string) string {
		return escape(pyStr(v))
	})
	for name, fn := range methods {
		env.AddFilter("py_"+name, func(_ minijinja.FilterState, v value.Value, args []value.Value, _ map[string]value.Value) (value.Value, error) {
			return fn(v, args)
		})
	}
	env.AddFilter("truncate", truncate)
	env.AddFilter("wordcount", func(_ minijinja.FilterState, v value.Value, _ []value.Value, _ map[string]value.Value) (value.Value, error) {
		return value.FromInt(int64(len(words.FindAllString(pyStr(v), -1)))), nil
	})
	escape := func(_ minijinja.FilterState, v value.Value, _ []value.Value, _ map[string]value.Value) (value.Value, error) {
		return value.FromString(html.EscapeString(pyStr(v))), nil
	}
	env.AddFilter("e", escape)
	env.AddFilter("escape", escape)
	return env
})

var words = regexp.MustCompile(`[\p{L}\p{N}_]+`)

// CheckTemplate reports syntax errors.
func CheckTemplate(source string) (err error) {
	defer recoverTo(&err)
	_, err = engine().TemplateFromString(rewriteMethods(source))
	return err
}

func execute(source string, data map[string]any) (out string, err error) {
	defer recoverTo(&err)
	t, err := engine().TemplateFromString(rewriteMethods(source))
	if err != nil {
		return "", err
	}
	ctx := make(map[string]value.Value, len(data))
	for k, v := range data {
		ctx[k] = toValue(v)
	}
	return t.Render(value.FromMap(ctx))
}

func recoverTo(err *error) {
	if r := recover(); r != nil {
		*err = fmt.Errorf("template engine: %v", r)
	}
}

// toValue keeps the difference between 1 and 1.0, as Python does.
func toValue(v any) value.Value {
	switch t := v.(type) {
	case map[string]any:
		m := make(map[string]value.Value, len(t))
		for k, e := range t {
			m[k] = toValue(e)
		}
		return value.FromMap(m)
	case []any:
		l := make([]value.Value, len(t))
		for i, e := range t {
			l[i] = toValue(e)
		}
		return value.FromSlice(l)
	case interface{ Int64() (int64, error) }: // json.Number
		if i, err := t.Int64(); err == nil {
			return value.FromInt(i)
		}
		f, _ := strconv.ParseFloat(fmt.Sprint(t), 64)
		return value.FromFloat(f)
	}
	return value.FromAny(v)
}

// pyStr is Python's str().
func pyStr(v value.Value) string {
	if s, ok := v.AsString(); ok {
		return s
	}
	if v.IsUndefined() {
		return ""
	}
	return pyRepr(v)
}

// pyRepr is Python's repr().
func pyRepr(v value.Value) string {
	if s, ok := v.AsString(); ok {
		quote := "'"
		if strings.Contains(s, "'") && !strings.Contains(s, `"`) {
			quote = `"`
		}
		return quote + strings.NewReplacer(`\`, `\\`, quote, `\`+quote, "\n", `\n`, "\r", `\r`, "\t", `\t`).Replace(s) + quote
	}
	if m, ok := v.AsMap(); ok {
		var parts []string
		for _, k := range sortedKeys(m) {
			parts = append(parts, pyRepr(value.FromString(k))+": "+pyRepr(m[k]))
		}
		return "{" + strings.Join(parts, ", ") + "}"
	}
	if l, ok := v.AsSlice(); ok {
		var parts []string
		for _, e := range l {
			parts = append(parts, pyRepr(e))
		}
		return "[" + strings.Join(parts, ", ") + "]"
	}
	if f, ok := v.AsFloat(); ok && v.IsActualFloat() && !math.IsInf(f, 0) && !math.IsNaN(f) {
		s := strconv.FormatFloat(f, 'f', -1, 64)
		if a := math.Abs(f); a != 0 && (a < 1e-4 || a >= 1e16) {
			return strconv.FormatFloat(f, 'e', -1, 64)
		}
		if !strings.Contains(s, ".") {
			s += ".0"
		}
		return s
	}
	return v.String()
}

func truncate(_ minijinja.FilterState, v value.Value, args []value.Value, kwargs map[string]value.Value) (value.Value, error) {
	length, killWords, end, leeway := int64(255), false, "...", int64(5)
	get := func(i int, name string) (value.Value, bool) {
		if i < len(args) {
			return args[i], true
		}
		a, ok := kwargs[name]
		return a, ok
	}
	if a, ok := get(0, "length"); ok {
		length, _ = a.AsInt()
	}
	if a, ok := get(1, "killwords"); ok {
		killWords = a.IsTrue()
	}
	if a, ok := get(2, "end"); ok {
		end = pyStr(a)
	}
	if a, ok := get(3, "leeway"); ok {
		leeway, _ = a.AsInt()
	}
	s := []rune(pyStr(v))
	if int64(len(s)) <= length+leeway {
		return value.FromString(string(s)), nil
	}
	cut := string(s[:max(0, int(length)-len([]rune(end)))])
	if !killWords {
		if i := strings.LastIndex(cut, " "); i >= 0 {
			cut = cut[:i]
		}
	}
	return value.FromString(cut + end), nil
}

type method func(v value.Value, args []value.Value) (value.Value, error)

var errArguments = errors.New("unsupported arguments")

func onString(fn func(s string, args []string) (value.Value, error)) method {
	return func(v value.Value, args []value.Value) (value.Value, error) {
		s, ok := v.AsString()
		if !ok {
			return value.Undefined(), fmt.Errorf("%s is not a string", v.Kind())
		}
		list := make([]string, len(args))
		for i, a := range args {
			list[i] = pyStr(a)
		}
		return fn(s, list)
	}
}

func strToStr(fn func(s string, args []string) string) method {
	return onString(func(s string, args []string) (value.Value, error) { return value.FromString(fn(s, args)), nil })
}

func trimmer(trim func(s, cutset string) string, space func(string, func(rune) bool) string) method {
	return strToStr(func(s string, args []string) string {
		if len(args) == 0 {
			return space(s, unicode.IsSpace)
		}
		return trim(s, args[0])
	})
}

func stringList(parts []string) value.Value {
	out := make([]value.Value, len(parts))
	for i, p := range parts {
		out[i] = value.FromString(p)
	}
	return value.FromSlice(out)
}

func affix(test func(s, affix string) bool) method {
	return onString(func(s string, args []string) (value.Value, error) {
		if len(args) != 1 {
			return value.Undefined(), errArguments
		}
		return value.FromBool(test(s, args[0])), nil
	})
}

func pairs(pick func(k string, v value.Value) value.Value) method {
	return func(v value.Value, _ []value.Value) (value.Value, error) {
		m, ok := v.AsMap()
		if !ok {
			return value.Undefined(), fmt.Errorf("%s is not a mapping", v.Kind())
		}
		out := make([]value.Value, 0, len(m))
		for _, k := range sortedKeys(m) {
			out = append(out, pick(k, m[k]))
		}
		return value.FromSlice(out), nil
	}
}

// methods are the Python methods usable in templates.
var methods map[string]method

func init() {
	methods = map[string]method{
		"upper": strToStr(func(s string, _ []string) string { return strings.ToUpper(s) }),
		"lower": strToStr(func(s string, _ []string) string { return strings.ToLower(s) }),
		"title": strToStr(func(s string, _ []string) string {
			prev := ' '
			return strings.Map(func(r rune) rune {
				defer func() { prev = r }()
				if unicode.IsLetter(prev) {
					return unicode.ToLower(r)
				}
				return unicode.ToUpper(r)
			}, s)
		}),
		"capitalize": strToStr(func(s string, _ []string) string {
			r := []rune(strings.ToLower(s))
			if len(r) > 0 {
				r[0] = unicode.ToUpper(r[0])
			}
			return string(r)
		}),
		"strip":  trimmer(strings.Trim, strings.TrimFunc),
		"lstrip": trimmer(strings.TrimLeft, strings.TrimLeftFunc),
		"rstrip": trimmer(strings.TrimRight, strings.TrimRightFunc),
		"removeprefix": strToStr(func(s string, a []string) string {
			return strings.TrimPrefix(s, strings.Join(a, ""))
		}),
		"removesuffix": strToStr(func(s string, a []string) string {
			return strings.TrimSuffix(s, strings.Join(a, ""))
		}),
		"startswith": affix(strings.HasPrefix),
		"endswith":   affix(strings.HasSuffix),
		"splitlines": onString(func(s string, _ []string) (value.Value, error) {
			s = strings.TrimSuffix(strings.ReplaceAll(s, "\r\n", "\n"), "\n")
			if s == "" {
				return value.FromSlice(nil), nil
			}
			return stringList(strings.Split(s, "\n")), nil
		}),
		"split": split(func(s, sep string, n int) []string { return strings.SplitN(s, sep, n) }, splitSpace),
		"rsplit": split(func(s, sep string, n int) []string {
			parts := strings.Split(s, sep)
			if n > 0 && len(parts) > n {
				head := len(parts) - n + 1
				parts = append([]string{strings.Join(parts[:head], sep)}, parts[head:]...)
			}
			return parts
		}, func(s string, _ int) []string { return strings.Fields(s) }),
		"replace": func(v value.Value, args []value.Value) (value.Value, error) {
			s, ok := v.AsString()
			if !ok || len(args) < 2 {
				return value.Undefined(), errArguments
			}
			n := int64(-1)
			if len(args) > 2 {
				n, _ = args[2].AsInt()
			}
			return value.FromString(strings.Replace(s, pyStr(args[0]), pyStr(args[1]), int(n))), nil
		},
		"find": onString(func(s string, args []string) (value.Value, error) {
			if len(args) != 1 {
				return value.Undefined(), errArguments
			}
			i := strings.Index(s, args[0])
			if i > 0 {
				i = len([]rune(s[:i]))
			}
			return value.FromInt(int64(i)), nil
		}),
		"count": onString(func(s string, args []string) (value.Value, error) {
			if len(args) != 1 {
				return value.Undefined(), errArguments
			}
			return value.FromInt(int64(strings.Count(s, args[0]))), nil
		}),
		"isdigit": onString(func(s string, _ []string) (value.Value, error) {
			return value.FromBool(s != "" && strings.Trim(s, "0123456789") == ""), nil
		}),
		"join": func(v value.Value, args []value.Value) (value.Value, error) {
			if len(args) != 1 {
				return value.Undefined(), errArguments
			}
			var parts []string
			for _, e := range args[0].Iter() {
				parts = append(parts, pyStr(e))
			}
			return value.FromString(strings.Join(parts, pyStr(v))), nil
		},
		"get": func(v value.Value, args []value.Value) (value.Value, error) {
			m, ok := v.AsMap()
			if !ok || len(args) == 0 {
				return value.Undefined(), errArguments
			}
			if e, ok := m[pyStr(args[0])]; ok {
				return e, nil
			}
			if len(args) > 1 {
				return args[1], nil
			}
			return value.None(), nil
		},
		"items": pairs(func(k string, v value.Value) value.Value {
			return value.FromSlice([]value.Value{value.FromString(k), v})
		}),
		"keys":   pairs(func(k string, _ value.Value) value.Value { return value.FromString(k) }),
		"values": pairs(func(_ string, v value.Value) value.Value { return v }),
	}
}

func split(bySep func(s, sep string, n int) []string, bySpace func(s string, n int) []string) method {
	return func(v value.Value, args []value.Value) (value.Value, error) {
		s, ok := v.AsString()
		if !ok {
			return value.Undefined(), fmt.Errorf("%s is not a string", v.Kind())
		}
		n := -1
		if len(args) > 1 {
			if limit, ok := args[1].AsInt(); ok && limit >= 0 {
				n = int(limit) + 1
			}
		}
		if len(args) == 0 || args[0].IsNone() {
			return stringList(bySpace(s, n)), nil
		}
		sep := pyStr(args[0])
		if sep == "" {
			return value.Undefined(), errors.New("empty separator")
		}
		return stringList(bySep(s, sep, n)), nil
	}
}

func splitSpace(s string, n int) []string {
	if n < 0 {
		return strings.Fields(s)
	}
	var out []string
	s = strings.TrimLeftFunc(s, unicode.IsSpace)
	for s != "" && len(out) < n-1 {
		i := strings.IndexFunc(s, unicode.IsSpace)
		if i < 0 {
			break
		}
		out = append(out, s[:i])
		s = strings.TrimLeftFunc(s[i:], unicode.IsSpace)
	}
	if s != "" {
		out = append(out, s)
	}
	return out
}
