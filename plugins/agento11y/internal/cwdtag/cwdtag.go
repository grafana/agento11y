// Package cwdtag owns the built-in cwd tag: the absolute working directory of
// a coding-agent session. The launchers record it on the generations they
// export with a mode that allows it, and the local viewer groups conversations
// by it.
//
// The path usually holds the OS account name (/Users/<name>/...), so it
// identifies the person even when the user id is a pseudonym. A generation
// exported as metadata_only therefore never carries it. A launcher leaves the
// tag out when it exports with that mode itself. The history exporter drops it
// when its target is metadata_only, and the local daemon drops it from the
// reduced copy it forwards in every mode but full. A local session records
// with full capture, so the viewer keeps the path on the machine.
//
// The rule lives here and not in the SDK's metadata_only strip: the SDK leaves
// user-provided tags alone by contract, and the plugin builds against a
// released SDK.
package cwdtag

import (
	"github.com/grafana/agento11y/go/agento11y"

	"github.com/grafana/agento11y/plugins/agento11y/internal/mapperutil"
)

// Key is the tag key.
const Key = "cwd"

// Allowed reports whether a generation exported with mode may carry the
// working directory. Every mode does except metadata_only, including the unset
// default, which exports as metadata_only.
func Allowed(mode agento11y.ContentCaptureMode) bool {
	return mapperutil.NormalizePayloadContentMode(mode) != agento11y.ContentCaptureModeMetadataOnly
}

// Set records dir under Key, unless dir is empty or a generation exported with
// mode may not carry it.
func Set(tags map[string]string, dir string, mode agento11y.ContentCaptureMode) {
	if dir == "" || !Allowed(mode) {
		return
	}
	tags[Key] = dir
}
