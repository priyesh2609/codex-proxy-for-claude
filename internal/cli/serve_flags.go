package cli

import (
	"errors"
	"flag"
	"io"
)

type serveFlags struct {
	probe, noRefresh bool
	startupIDFile    string
}

func parseServeFlags(args []string) (serveFlags, error) {
	var out serveFlags
	f := flag.NewFlagSet("serve", flag.ContinueOnError)
	f.SetOutput(io.Discard)
	f.BoolVar(&out.probe, "phase0-probe", false, "")
	f.BoolVar(&out.noRefresh, "acceptance-no-refresh", false, "")
	f.StringVar(&out.startupIDFile, "startup-id-file", "", "")
	if f.Parse(args) != nil || f.NArg() != 0 || out.noRefresh && !out.probe || out.probe && (!out.noRefresh || out.startupIDFile == "") || !out.noRefresh && out.startupIDFile != "" {
		return serveFlags{}, errors.New("probe_flags_rejected")
	}
	return out, nil
}
