package codex

import (
	"bytes"
	"encoding/json"
	"testing"

	"github.com/risadams/janus/internal/responses"
)

// FuzzWithoutInstallationID holds the capture's copy of a request body to
// two promises, whatever the body: the installation id is gone from it,
// and a body that carries none is kept as it came.
func FuzzWithoutInstallationID(f *testing.F) {
	for _, seed := range []string{
		turn,
		`{"client_metadata":{"installation_id":"ab"},"input":"ab"}`,
		`{"client_metadata":{"installation_id":"<inst-0001>"}}`,
		`{"client_metadata":{"installation_id":"inst\"0001-quoted"},"input":"inst\"0001-quoted"}`,
		`{"client_metadata":{"installation_id":""}}`,
		`{"client_metadata":{"installation_id":7}}`,
		`{"client_metadata":{"installation_id":"inst\/0001\u0041-escaped"},"input":"inst\/0001\u0041-escaped"}`,
		`{"input":"x"}`,
		`not json`,
		``,
	} {
		f.Add([]byte(seed))
	}
	f.Fuzz(func(t *testing.T, body []byte) {
		kept := withoutInstallationID(body)
		req, err := responses.ParseRequest(body)
		if err != nil {
			if !bytes.Equal(kept, body) {
				t.Fatalf("a body Janus cannot read was changed: %q became %q", body, kept)
			}
			return
		}
		id, ok := req.ClientMetadata()["installation_id"]
		if !ok || id == "" {
			if !bytes.Equal(kept, body) {
				t.Fatalf("a body without an id was changed: %q became %q", body, kept)
			}
			return
		}
		quoted, _ := json.Marshal(id)
		if bytes.Contains(kept, quoted) {
			t.Fatalf("the id %s is still in %q", quoted, kept)
		}
		if after, err := responses.ParseRequest(kept); err == nil && after.ClientMetadata()["installation_id"] == id {
			t.Fatalf("the id %q is still the installation id in %q", id, kept)
		}
	})
}
