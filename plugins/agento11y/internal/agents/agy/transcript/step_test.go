package transcript

import "testing"

func TestUserRequest(t *testing.T) {
	for _, tc := range []struct{ name, content, want string }{
		{"metadata is dropped", "<USER_REQUEST>\nhello\n</USER_REQUEST>\n<ADDITIONAL_METADATA>private</ADDITIONAL_METADATA>", "hello"},
		{"multi-line", "<USER_REQUEST>\nline one\nline two\n</USER_REQUEST>", "line one\nline two"},
		// A pasted closing tag stays in the prompt, as Cursor's <user_query>
		// split keeps one.
		{"quoted closing tag", "<USER_REQUEST>\nwhy does\n</USER_REQUEST>\nappear here?\n</USER_REQUEST>\n<ADDITIONAL_METADATA>x</ADDITIONAL_METADATA>", "why does\n</USER_REQUEST>\nappear here?"},
		{"no wrapper", "hello", ""},
		{"no closing tag", "<USER_REQUEST>\nhello", ""},
		{"empty", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := UserRequest(tc.content); got != tc.want {
				t.Fatalf("UserRequest() = %q, want %q", got, tc.want)
			}
		})
	}
}
