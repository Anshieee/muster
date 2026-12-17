package tmux

import (
	"encoding/json"

	fleet "github.com/futurelastic/muster"
)

// bypassConsentSetting is the CLI setting that suppresses the terminal
// runtime's one-time "Bypass Permissions mode" acceptance screen.
const bypassConsentSetting = "skipDangerousModePermissionPrompt"

// withBypassConsentSuppressed returns compact launch settings carrying
// skipDangerousModePermissionPrompt: true, preserving every other key the create
// sent. Settings must already have been validated for PermissionModeBypass;
// empty means absent.
//
// muster #601: a bypass session launched with isolateConfiguration does not
// load the user-level setting that would suppress the acceptance screen, so the
// screen stops the session before the first prompt is delivered. Writing the
// key into the session's own launch settings suppresses it for every bypass
// launch. The merged document is validated again so a caller close to the size
// limit cannot make it over-size and silently lose the whole --settings flag.
func withBypassConsentSuppressed(settings string) (json.RawMessage, error) {
	doc := map[string]json.RawMessage{}
	if settings != "" {
		if err := json.Unmarshal([]byte(settings), &doc); err != nil {
			return nil, err
		}
	}
	doc[bypassConsentSetting] = json.RawMessage("true")
	merged, err := json.Marshal(doc)
	if err != nil {
		return nil, err
	}
	compact, err := fleet.ValidateLaunchSettings(fleet.PermissionModeBypass, merged)
	if err != nil {
		return nil, err
	}
	return json.RawMessage(compact), nil
}
