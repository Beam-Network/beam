package main

import (
	"flag"
	"testing"
)

func TestRunSeatsRolloutDefaults(t *testing.T) {
	for _, tc := range []struct {
		setting           string
		args              []string
		enabled, explicit bool
	}{
		{"", nil, true, false}, {"true", nil, true, true}, {"1", nil, true, true}, {"on", nil, true, true},
		{"false", nil, false, true}, {"0", nil, false, true}, {"off", nil, false, true}, {"typo", nil, false, true},
		{"", []string{"--run-seats=false"}, false, true}, {"false", []string{"--run-seats=true"}, true, true},
	} {
		t.Run(tc.setting+"/"+fmtArgs(tc.args), func(t *testing.T) {
			t.Setenv("BEAM_RUN_SEATS", tc.setting)
			flags := flag.NewFlagSet("test", flag.ContinueOnError)
			enabled := runSeatsFlag(flags)
			if err := flags.Parse(tc.args); err != nil {
				t.Fatal(err)
			}
			if *enabled != tc.enabled {
				t.Fatalf("enabled = %t, want %t", *enabled, tc.enabled)
			}
			if explicit := runSeatsExplicit(flags); explicit != tc.explicit {
				t.Fatalf("explicit = %t, want %t", explicit, tc.explicit)
			}
		})
	}
}

func fmtArgs(args []string) string {
	if len(args) == 0 {
		return "default"
	}
	return args[0]
}
