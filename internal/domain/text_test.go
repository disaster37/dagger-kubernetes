package domain

import "testing"

func TestStripANSI(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want string
	}{
		{name: "empty", in: "", want: ""},
		{name: "plain", in: "build", want: "build"},
		{name: "sgr bold", in: "\x1b[1mName\x1b[0m", want: "Name"},
		{name: "sgr with params", in: "\x1b[38;5;196mred\x1b[m", want: "red"},
		{name: "osc hyperlink", in: "\x1b]8;;https://example.test\x07link\x1b]8;;\x07", want: "link"},
		{name: "osc terminated by ST", in: "\x1b]0;title\x1b\\name", want: "name"},
		{name: "charset designation", in: "\x1b(Btext", want: "text"},
		{name: "c1 csi", in: "\u009b1mName\u009b0m", want: "Name"},
		// A remaining BEL is not an escape sequence and is left to StripControl.
		{name: "lone control kept", in: "a\x07b", want: "a\x07b"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := StripANSI(tt.in); got != tt.want {
				t.Fatalf("StripANSI(%q) = %q, want %q", tt.in, got, tt.want)
			}
		})
	}
}

func TestStripControl(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want string
	}{
		{name: "empty", in: "", want: ""},
		{name: "plain", in: "build", want: "build"},
		{name: "styled name", in: "\x1b[1mName\x1b[0m", want: "Name"},
		{name: "c0 controls", in: "a\x00b\x01c\x1fd", want: "abcd"},
		{name: "del", in: "a\x7fb", want: "ab"},
		{name: "c1 controls", in: "a\u0085b\u009fc", want: "abc"},
		{name: "tab newline carriage", in: "a\tb\nc\rd", want: "abcd"},
		{name: "c1 csi followed by params", in: "\u009b1mName\u009b0m", want: "Name"},
		{name: "unicode kept", in: "café-构建", want: "café-构建"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := StripControl(tt.in); got != tt.want {
				t.Fatalf("StripControl(%q) = %q, want %q", tt.in, got, tt.want)
			}
		})
	}
}

func TestIsJSONSafeText(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want bool
	}{
		{name: "empty", in: "", want: true},
		{name: "identifier", in: "check-1/Name", want: true},
		{name: "unicode", in: "café", want: true},
		{name: "quote and backslash", in: `a"b\c`, want: true},
		{name: "ansi", in: "\x1b[1mName\x1b[0m", want: false},
		{name: "bel", in: "a\x07b", want: false},
		{name: "invalid utf8", in: string([]byte{'a', 0xff}), want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := IsJSONSafeText(tt.in); got != tt.want {
				t.Fatalf("IsJSONSafeText(%q) = %v, want %v", tt.in, got, tt.want)
			}
		})
	}
}
