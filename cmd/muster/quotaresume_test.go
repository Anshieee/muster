package main

import (
	"slices"
	"strings"
	"testing"

	fleet "github.com/futurelastic/muster"
)

// muster #623: the `quota` settings.

func TestQuotaConfig(t *testing.T) {
	parse := func(quota string) (*fileConfig, error) {
		raw := `{"principals":[{"name":"p","token":"t"}]`
		if quota != "" {
			raw += `,"quota":` + quota
		}
		return parseConfig("config.json", []byte(raw+"}"))
	}
	for name, tc := range map[string]struct {
		quota string
		mode  fleet.QuotaResumeMode
		text  string
		bad   string // a part of the refusal
	}{
		"absent":       {"", fleet.QuotaResumeOff, fleet.DefaultQuotaResumeText, ""},
		"empty object": {`{}`, fleet.QuotaResumeOff, fleet.DefaultQuotaResumeText, ""},
		"off":          {`{"resumeAfterReset":"off"}`, fleet.QuotaResumeOff, fleet.DefaultQuotaResumeText, ""},
		"on":           {`{"resumeAfterReset":"on","resumeText":"carry on"}`, fleet.QuotaResumeOn, "carry on", ""},
		"bad mode":     {`{"resumeAfterReset":"yes"}`, "", "", "resumeAfterReset"},
		"empty text":   {`{"resumeText":""}`, "", "", "resumeText is empty"},
		"blank text":   {`{"resumeText":"  "}`, "", "", "resumeText is empty"},
		"slash":        {`{"resumeText":"/clear"}`, "", "", "may not start with"},
		"bang":         {`{"resumeText":" !ls"}`, "", "", "may not start with"},
		"unknown key":  {`{"resume":"on"}`, "", "", "unknown field"},
	} {
		c, err := parse(tc.quota)
		if tc.bad != "" {
			if err == nil || !strings.Contains(err.Error(), tc.bad) {
				t.Errorf("%s: err = %v, want one naming %q", name, err, tc.bad)
			}
			continue
		}
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		if mode, text := c.quotaResume(); mode != tc.mode || text != tc.text {
			t.Errorf("%s: %q %q, want %q %q", name, mode, text, tc.mode, tc.text)
		}
	}
	if mode, _ := (*fileConfig)(nil).quotaResume(); mode != fleet.QuotaResumeOff {
		t.Errorf("no config file: %q", mode)
	}

	// Checked at start and by the doctor.
	env := func(dir string) func(string) string {
		return func(k string) string {
			if k == "FLEET_STATE_DIR" {
				return dir
			}
			return ""
		}
	}
	on, err := parse(`{"resumeAfterReset":"on"}`)
	if err != nil {
		t.Fatal(err)
	}
	if err := validateConfigExtras(on, env("")); err == nil || !strings.Contains(err.Error(), "FLEET_STATE_DIR") {
		t.Errorf("on without a state directory: %v", err)
	}
	if err := validateConfigExtras(on, env(t.TempDir())); err != nil {
		t.Errorf("on with a state directory: %v", err)
	}
	long, err := parse(`{"resumeText":"` + strings.Repeat("x", 2000) + `"}`)
	if err != nil {
		t.Fatal(err)
	}
	long.MaxInputBytes = 1500
	if err := validateConfigExtras(long, env("")); err == nil || !strings.Contains(err.Error(), "input limit") {
		t.Errorf("text over the input limit: %v", err)
	}

	// A live edit is refused: the settings are read at start.
	off, err := parse(`{"resumeAfterReset":"off"}`)
	if err != nil {
		t.Fatal(err)
	}
	plain, err := parse("")
	if err != nil {
		t.Fatal(err)
	}
	if got := restartOnly(plain, on); !slices.Contains(got, "quota") {
		t.Errorf("off to on: restartOnly = %v", got)
	}
	if got := restartOnly(plain, off); slices.Contains(got, "quota") {
		t.Errorf("absent to off: restartOnly = %v", got)
	}
}
