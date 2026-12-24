package skilldetect

import (
	"encoding/json"
	"testing"
)

func TestScriptLoad(t *testing.T) {
	input := func(script string) json.RawMessage {
		data, err := json.Marshal(map[string]string{"script": script})
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	tests := []struct {
		name  string
		raw   json.RawMessage
		skill string
		want  bool
	}{
		{"double quotes", input(`tools.Skill({skill: "review"})`), "review", true},
		{"single quotes", input(`tools.Skill({skill: 'review'})`), "review", true},
		{"backticks", input("tools.Skill({skill: `review`})"), "review", true},
		{"bare Skill call", input(`Skill({skill: "review"})`), "review", true},
		{"space before paren", input(`tools.Skill ({skill: "review"})`), "review", true},
		{"second call loads it", input(`tools.Bash({command: "ls"}); tools.Skill({skill: "review"})`), "review", true},
		{"nested call in arguments", input(`tools.Skill({skill: "review", args: pick(1, 2)})`), "review", true},
		{"namespaced name", input(`tools.Skill({skill: "org:plugin:review"})`), "org:plugin:review", true},
		{"different skill", input(`tools.Skill({skill: "other"})`), "review", false},
		{"Skill call inside a string is not a load", input(`const s = 'Skill({skill: "review"})'`), "review", false},
		{"closing paren inside a string does not end the call", input(`tools.Skill({note: "x)y", skill: "review"})`), "review", true},
		{"Skill call inside a line comment is not a load", input(`// tools.Skill({skill: "review"})`), "review", false},
		{"Skill call inside a block comment is not a load", input(`/* tools.Skill({skill: "review"}) */`), "review", false},
		{"Skill call inside a template literal is not a load", input("const s = `Skill({skill: \"review\"})`"), "review", false},
		{"Skill call inside a template interpolation is a load", input("const s = `${tools.Skill({skill: \"review\"})}`"), "review", true},
		{"Skill call inside a nested template interpolation is a load", input("const s = `${`x${tools.Skill({skill: 'review'})}`}`"), "review", true},
		{"Skill call in template text after an interpolation is not a load", input("const s = `${x} Skill({skill: \"review\"})`"), "review", false},
		{"escaped interpolation is template text, not a load", input("const s = `\\${tools.Skill({skill: \"review\"})}`"), "review", false},
		{"brace inside a string in an interpolation does not end it", input("const s = `${tools.Skill({skill: \"review\", note: \"}\"})}`"), "review", true},
		{"paren in template text inside the arguments does not end the call", input("tools.Skill({skill: \"review\", note: `)${1}`})"), "review", true},
		{"escaped quote inside the call does not end it", input(`tools.Skill({note: "a\" ) b", skill: "review"})`), "review", true},
		{"unterminated string is skipped to the end, no load", input(`tools.Skill({skill: "review`), "review", false},
		{"name after the call", input(`tools.Skill({skill: "other"}); tools.Bash({command: "cat review"})`), "review", false},
		{"name in a later string", input(`tools.Skill({skill: "other"}); const s = "review"`), "review", false},
		{"no Skill call", input(`tools.Bash({command: "ls"})`), "review", false},
		{"longer identifier", input(`mySkill({skill: "review"})`), "review", false},
		{"Skill without a call", input(`const Skill = "review"`), "review", false},
		{"name not quoted", input(`tools.Skill({skill: review})`), "review", false},
		{"name is a prefix", input(`tools.Skill({skill: "reviewer"})`), "review", false},
		{"empty name", input(`tools.Skill({skill: "review"})`), "", false},
		{"missing input", nil, "review", false},
		{"malformed JSON", json.RawMessage(`{"script":"tools.Skill(`), "review", false},
		{"missing script", json.RawMessage(`{"code":"tools.Skill({skill: \"review\"})"}`), "review", false},
		{"script not a string", json.RawMessage(`{"script":42}`), "review", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := ScriptLoad(tt.raw, tt.skill); got != tt.want {
				t.Errorf("ScriptLoad() = %v, want %v", got, tt.want)
			}
		})
	}
}
