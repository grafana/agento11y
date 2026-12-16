package claudecode

import (
	"slices"
	"testing"
	"time"

	"github.com/grafana/agento11y/go/agento11y"
)

// Only records made before the newest delivered metrics were collected are
// remembered: a record made after it has no delivered metrics, so the retry
// must record it again. Earlier hooks' keys always stay.
func TestRecordClientsKeysCoverOnlyDeliveredRecords(t *testing.T) {
	clients := newRecordClients(nil, agento11y.Config{}, []string{"generation:earlier"})

	_, recordedFirst := clients.forRecord("generation:first")
	recordedFirst()
	deliveredAt := time.Now()
	_, recordedLater := clients.forRecord("tool:later")
	time.Sleep(time.Millisecond)
	recordedLater()

	if got, want := clients.keys(deliveredAt), []string{"generation:earlier", "generation:first"}; !slices.Equal(got, want) {
		t.Fatalf("keys = %v, want %v", got, want)
	}
	if got, want := clients.keys(time.Time{}), []string{"generation:earlier"}; !slices.Equal(got, want) {
		t.Fatalf("keys with nothing delivered = %v, want %v", got, want)
	}
}

// A chunk forgets only the keys it sent, with or without metrics, so the keys
// of turns a later hook sends survive.
func TestRecordClientsTakeSent(t *testing.T) {
	clients := newRecordClients(nil, agento11y.Config{}, []string{"generation:earlier"})
	clients.quiet = &agento11y.Client{}
	_, recorded := clients.forRecord("generation:earlier")
	recorded()
	_, recorded = clients.forRecord("tool:new")
	recorded()

	sent := clients.takeSent()
	if want := []string{"generation:earlier", "tool:new"}; !slices.Equal(sent, want) {
		t.Fatalf("takeSent = %v, want %v", sent, want)
	}
	if again := clients.takeSent(); len(again) != 0 {
		t.Fatalf("second takeSent = %v, want nothing", again)
	}
	remembered := []string{"generation:earlier", "generation:later"}
	if got, want := withoutKeys(remembered, sent), []string{"generation:later"}; !slices.Equal(got, want) {
		t.Fatalf("withoutKeys = %v, want %v", got, want)
	}
	if got := withoutKeys(remembered, nil); !slices.Equal(got, remembered) {
		t.Fatalf("withoutKeys with nothing sent = %v, want %v", got, remembered)
	}
}
