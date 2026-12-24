package service

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"

	fleet "github.com/futurelastic/muster"
)

// quotaResumeMaxBody bounds the resume call's body: it holds one credential
// name.
const quotaResumeMaxBody = 4 << 10

// handleQuotaResume is POST /v1/runtimes/{runtime}/quota/resume (muster #623):
// a person asking for the cut-off sessions of one runtime to be resumed now,
// with the setting off and before the reset time if they like — the probe keeps
// the cost of being early to one message.
func handleQuotaResume(svc *Service) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var body fleet.QuotaResumeRequest
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, quotaResumeMaxBody))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&body); err != nil && !errors.Is(err, io.EOF) {
			writeError(w, &fleet.Error{Kind: fleet.ErrorInvalid,
				Message: "malformed JSON body: " + err.Error(), Machine: svc.Self()})
			return
		}
		principal := ""
		if p, ok := principalOf(r); ok {
			principal = p.Name
		}
		got, started, ferr := svc.startQuotaResume(r.Context(), fleet.RuntimeId(r.PathValue("runtime")), principal, body.Credential)
		if ferr != nil {
			writeError(w, ferr)
			return
		}
		status := http.StatusOK
		if started {
			status = http.StatusAccepted
		}
		writeJSON(w, status, got)
	}
}
