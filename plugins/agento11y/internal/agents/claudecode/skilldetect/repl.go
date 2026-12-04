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
// Strings and comments are skipped, so a Skill call quoted as text and a
// parenthesis inside a string do not count. The name itself is still a
// substring search over the call's argument list, so a quoted name inside
// a comment or another string in the arguments can count. Regular
// expression literals are not skipped: a Skill( inside one can still
// misread.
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
	for i := 0; i < len(script); {
		// A Skill token inside a string or a comment is text, not a call.
		if next := skipStringOrComment(script, i); next != i {
			i = next
			continue
		}
		if !strings.HasPrefix(script[i:], "Skill") {
			i++
			continue
		}
		j := i
		i = j + len("Skill")
		// The match must be its own identifier, not the tail of a longer
		// one such as mySkill.
		if j > 0 {
			if c := rune(script[j-1]); c == '_' || c == '$' || unicode.IsLetter(c) || unicode.IsDigit(c) {
				continue
			}
		}
		k := i
		for k < len(script) && (script[k] == ' ' || script[k] == '\t' || script[k] == '\n') {
			k++
		}
		if k >= len(script) || script[k] != '(' {
			continue
		}
		// Scan the call's argument list, balancing parentheses so a name
		// after the closing paren does not count. Parentheses inside
		// strings and comments do not balance.
		depth := 0
		end := len(script)
		for m := k; m < len(script); {
			if next := skipStringOrComment(script, m); next != m {
				m = next
				continue
			}
			switch script[m] {
			case '(':
				depth++
			case ')':
				depth--
				if depth == 0 {
					end = m
					m = len(script)
					continue
				}
			}
			m++
		}
		for _, q := range quoted {
			if strings.Contains(script[k:end], q) {
				return true
			}
		}
	}
	return false
}

// skipStringOrComment returns the index just past the string literal or
// comment starting at i, or i when script[i] starts neither. An
// unterminated literal or comment runs to the end of the script.
func skipStringOrComment(script string, i int) int {
	if i >= len(script) {
		return i
	}
	switch script[i] {
	case '"', '\'', '`':
		quote := script[i]
		for j := i + 1; j < len(script); j++ {
			switch script[j] {
			case '\\':
				j++
			case quote:
				return j + 1
			case '$':
				// A ${...} interpolation inside a template literal is
				// code, not string text: skip the block, then resume
				// the literal after its closing brace.
				if quote == '`' && j+1 < len(script) && script[j+1] == '{' {
					j = skipBraces(script, j+1) - 1
				}
			}
		}
		return len(script)
	case '/':
		if i+1 < len(script) && script[i+1] == '/' {
			j := strings.IndexByte(script[i:], '\n')
			if j < 0 {
				return len(script)
			}
			return i + j + 1
		}
		if i+1 < len(script) && script[i+1] == '*' {
			j := strings.Index(script[i+2:], "*/")
			if j < 0 {
				return len(script)
			}
			return i + 2 + j + 2
		}
	}
	return i
}

// skipBraces returns the index just past the brace block starting at the
// '{' at i, skipping nested braces and string literals inside it.
func skipBraces(script string, i int) int {
	depth := 0
	for j := i; j < len(script); {
		if next := skipStringOrComment(script, j); next != j {
			j = next
			continue
		}
		switch script[j] {
		case '{':
			depth++
		case '}':
			depth--
			if depth == 0 {
				return j + 1
			}
		}
		j++
	}
	return len(script)
}
