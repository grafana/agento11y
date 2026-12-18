package skilldetect

import (
	"encoding/json"
	"strings"
	"unicode"
	"unicode/utf8"
)

// ScriptLoad reports whether a REPL tool call's script loads the named
// skill. The REPL tool runs a script with the model's tools in scope, so a
// load is a Skill call inside the script text — tools.Skill({skill:
// "name"}) — rather than a structured input field like the Skill tool's.
// Only the call's own argument list counts: a name the script mentions
// elsewhere, for example as a later command's argument, is not a load.
// Strings, comments and template literal text are skipped, so a Skill call
// quoted as text and a parenthesis inside a string do not count; a
// ${...} interpolation inside a template literal is code, so a Skill call
// there does count. The name itself is still a substring search over the
// call's argument list, so a quoted name inside a comment or another string
// in the arguments can count. Regular expression literals are not skipped:
// a Skill( inside one can still misread.
func ScriptLoad(input json.RawMessage, name string) bool {
	if name == "" || !utf8.Valid(input) {
		return false
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(input, &fields); err != nil {
		return false
	}
	var script string
	if err := json.Unmarshal(fields["script"], &script); err != nil {
		return false
	}
	quoted := []string{`"` + name + `"`, "'" + name + "'", "`" + name + "`"}
	// Scan the code mask, where string, comment and template text is
	// blanked but interpolation code is kept, so only a Skill token the
	// script would execute is seen. The mask is the same length as the
	// script, so offsets still index the original for the name search.
	code := maskNonCode(script)
	for i := 0; i < len(code); {
		if !strings.HasPrefix(code[i:], "Skill") {
			i++
			continue
		}
		j := i
		i = j + len("Skill")
		// The match must be its own identifier, not the tail of a longer
		// one such as mySkill.
		if j > 0 {
			if c := rune(code[j-1]); c == '_' || c == '$' || unicode.IsLetter(c) || unicode.IsDigit(c) {
				continue
			}
		}
		k := i
		for k < len(code) && (code[k] == ' ' || code[k] == '\t' || code[k] == '\n') {
			k++
		}
		if k >= len(code) || code[k] != '(' {
			continue
		}
		// Scan the call's argument list, balancing parentheses so a name
		// after the closing paren does not count. Parentheses inside
		// strings, comments and template text are blank in the mask and
		// do not balance.
		depth := 0
		end := len(code)
		for m := k; m < len(code); m++ {
			switch code[m] {
			case '(':
				depth++
			case ')':
				depth--
				if depth == 0 {
					end = m
					m = len(code)
				}
			}
		}
		for _, q := range quoted {
			if strings.Contains(script[k:end], q) {
				return true
			}
		}
	}
	return false
}

// maskNonCode returns script with every byte that is not executable code
// replaced by a space, at the same length and offsets: string literals,
// comments and template literal text are blanked, while code inside a
// template literal's ${...} interpolations is kept, nested templates
// included. An unterminated literal or comment runs to the end of the
// script.
func maskNonCode(script string) string {
	out := []byte(script)
	blank := func(i int) {
		if out[i] != '\n' {
			out[i] = ' '
		}
	}
	// interpolations holds the brace depth of each open ${...}, innermost
	// last, so an interpolation's closing brace can be told from an object
	// or block brace inside it. inTemplate reports whether the scan is in
	// template literal text rather than code; a nested template inside an
	// interpolation flips it and flips it back at its closing backtick.
	var interpolations []int
	inTemplate := false
	for i := 0; i < len(script); {
		c := script[i]
		if inTemplate {
			switch {
			case c == '\\':
				blank(i)
				i++
				if i < len(script) {
					blank(i)
					i++
				}
			case c == '$' && i+1 < len(script) && script[i+1] == '{':
				blank(i)
				blank(i + 1)
				i += 2
				interpolations = append(interpolations, 1)
				inTemplate = false
			default:
				blank(i)
				i++
				if c == '`' {
					inTemplate = false
				}
			}
			continue
		}
		switch c {
		case '"', '\'':
			quote := c
			blank(i)
			i++
			for i < len(script) {
				c = script[i]
				blank(i)
				i++
				if c == '\\' && i < len(script) {
					blank(i)
					i++
				} else if c == quote {
					break
				}
			}
		case '`':
			blank(i)
			i++
			inTemplate = true
		case '/':
			if i+1 < len(script) && script[i+1] == '/' {
				for i < len(script) && script[i] != '\n' {
					blank(i)
					i++
				}
			} else if i+1 < len(script) && script[i+1] == '*' {
				blank(i)
				blank(i + 1)
				i += 2
				for i < len(script) {
					if script[i] == '*' && i+1 < len(script) && script[i+1] == '/' {
						blank(i)
						blank(i + 1)
						i += 2
						break
					}
					blank(i)
					i++
				}
			} else {
				i++
			}
		case '{':
			if len(interpolations) > 0 {
				interpolations[len(interpolations)-1]++
			}
			i++
		case '}':
			if len(interpolations) > 0 {
				interpolations[len(interpolations)-1]--
				if interpolations[len(interpolations)-1] == 0 {
					interpolations = interpolations[:len(interpolations)-1]
					blank(i)
					inTemplate = true
				}
			}
			i++
		default:
			i++
		}
	}
	return string(out)
}
