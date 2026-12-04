package cwdtag_test

import (
	"testing"

	"github.com/grafana/agento11y/go/agento11y"

	"github.com/grafana/agento11y/plugins/agento11y/internal/cwdtag"
)

const dir = "/Users/robin.example/src/nordwind"

func TestSet(t *testing.T) {
	cases := []struct {
		name string
		mode agento11y.ContentCaptureMode
		want bool
	}{
		{name: "full", mode: agento11y.ContentCaptureModeFull, want: true},
		{name: "full_with_metadata_spans", mode: agento11y.ContentCaptureModeFullWithMetadataSpans, want: true},
		{name: "no_tool_content", mode: agento11y.ContentCaptureModeNoToolContent, want: true},
		{name: "metadata_only", mode: agento11y.ContentCaptureModeMetadataOnly, want: false},
		// The unset mode exports as metadata_only, so it leaves the path out too.
		{name: "default", mode: agento11y.ContentCaptureModeDefault, want: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tags := map[string]string{"git.branch": "main"}
			cwdtag.Set(tags, dir, tc.mode)

			got, present := tags[cwdtag.Key]
			if present != tc.want {
				t.Fatalf("cwd tag present = %v, want %v (tags %v)", present, tc.want, tags)
			}
			if tc.want && got != dir {
				t.Fatalf("cwd tag = %q, want %q", got, dir)
			}
			if tags["git.branch"] != "main" {
				t.Fatalf("Set changed another tag: %v", tags)
			}
			if cwdtag.Allowed(tc.mode) != tc.want {
				t.Fatalf("Allowed(%s) = %v, want %v", tc.name, cwdtag.Allowed(tc.mode), tc.want)
			}
		})
	}
}

func TestSet_EmptyDirectory(t *testing.T) {
	tags := map[string]string{}
	cwdtag.Set(tags, "", agento11y.ContentCaptureModeFull)
	if _, present := tags[cwdtag.Key]; present {
		t.Fatalf("an empty directory must not set the tag: %v", tags)
	}
}
