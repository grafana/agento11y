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
		j := strings.Index(script[i:], "Skill")
		if j < 0 {
			return false
		}
		j += i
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
		// after the closing paren does not count.
		depth := 0
		end := len(script)
		for m := k; m < len(script); m++ {
			switch script[m] {
			case '(':
				depth++
			case ')':
				depth--
				if depth == 0 {
					end = m
					m = len(script)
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
