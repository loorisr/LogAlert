package render

import "strings"

// The template engine has filters but none of Python's methods. Templates
// written for LoggiFly may use them, so `x.split(' ')[0]` is rewritten to
// `(x|py_split(' '))[0]` before compilation.

var expressionKeywords = map[string]bool{
	"in": true, "not": true, "and": true, "or": true, "is": true,
	"if": true, "elif": true, "else": true, "for": true, "set": true,
}

func rewriteMethods(tpl string) string {
	var out strings.Builder
	raw := false
	for tpl != "" {
		i := strings.Index(tpl, "{")
		if i < 0 || i+1 >= len(tpl) {
			break
		}
		var end string
		switch tpl[i+1] {
		case '{':
			end = "}}"
		case '%':
			end = "%}"
		case '#':
			end = "#}"
		default:
			out.WriteString(tpl[:i+1])
			tpl = tpl[i+1:]
			continue
		}
		out.WriteString(tpl[:i+2])
		tpl = tpl[i+2:]
		n := blockEnd(tpl, end)
		if n < 0 {
			break
		}
		body := tpl[:n]
		tag := strings.Trim(body, " \t\r\n-+")
		switch {
		case end == "%}" && tag == "endraw":
			raw = false
			out.WriteString(body)
		case raw || end == "#}":
			out.WriteString(body)
		case end == "%}" && tag == "raw":
			raw = true
			out.WriteString(body)
		default:
			out.WriteString(rewriteExpression(body))
		}
		out.WriteString(end)
		tpl = tpl[n+2:]
	}
	out.WriteString(tpl)
	return out.String()
}

// blockEnd finds the end marker outside of string literals.
func blockEnd(s, end string) int {
	for i := 0; i < len(s); i++ {
		if end != "#}" && (s[i] == '\'' || s[i] == '"') {
			i = stringEnd(s, i) - 1
		} else if strings.HasPrefix(s[i:], end) {
			return i
		}
	}
	return -1
}

// stringEnd returns the index after the literal starting at i.
func stringEnd(s string, i int) int {
	quote := s[i]
	for i++; i < len(s); i++ {
		if s[i] == '\\' {
			i++
		} else if s[i] == quote {
			return i + 1
		}
	}
	return len(s)
}

func isWord(c byte) bool {
	return c == '_' || c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= 0x80
}

func wordEnd(s string, i int) int {
	for i < len(s) && isWord(s[i]) {
		i++
	}
	return i
}

// closing returns the index of the bracket matching the one at i, or -1.
func closing(s string, i int) int {
	depth := 0
	for ; i < len(s); i++ {
		switch s[i] {
		case '\'', '"':
			i = stringEnd(s, i) - 1
		case '(', '[', '{':
			depth++
		case ')', ']', '}':
			if depth--; depth == 0 {
				return i
			}
		}
	}
	return -1
}

func rewriteExpression(s string) string {
	out := ""
	start := -1 // where the current operand begins in out
	for i := 0; i < len(s); {
		c := s[i]
		switch {
		case c == ' ' || c == '\t' || c == '\n' || c == '\r':
			out += s[i : i+1]
			i++
		case c == '\'' || c == '"':
			end := stringEnd(s, i)
			start = len(out)
			out += s[i:end]
			i = end
		case c == '(' || c == '[' || c == '{':
			end := closing(s, i)
			if end < 0 {
				return out + s[i:]
			}
			if start < 0 {
				start = len(out)
			}
			out += s[i:i+1] + rewriteExpression(s[i+1:end]) + s[end:end+1]
			i = end + 1
		case c == '.' && start >= 0 && i+1 < len(s) && isWord(s[i+1]):
			end := wordEnd(s, i+1)
			name := s[i+1 : end]
			if _, known := methods[name]; known && end < len(s) && s[end] == '(' {
				if stop := closing(s, end); stop >= 0 {
					args := rewriteExpression(s[end+1 : stop])
					out = out[:start] + "(" + out[start:] + "|py_" + name + "(" + args + "))"
					i = stop + 1
					continue
				}
			}
			out += s[i:end]
			i = end
		case isWord(c):
			end := wordEnd(s, i)
			start = len(out)
			if expressionKeywords[s[i:end]] {
				start = -1
			}
			out += s[i:end]
			i = end
		default:
			start = -1
			out += s[i : i+1]
			i++
		}
	}
	return out
}
