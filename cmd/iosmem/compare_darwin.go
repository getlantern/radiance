package main

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

func cmdCompare(args []string) error {
	if os.Geteuid() == 0 {
		return asSudoUser()
	}
	fs := flag.NewFlagSet("compare", flag.ExitOnError)
	rc, device := runFlags(fs)
	a := fs.String("a", "", "baseline simulator target")
	b := fs.String("b", "", "candidate simulator target")
	aServers := fs.String("a-servers-bin", "", "iosmem binary running A's servers (default -servers-bin)")
	bServers := fs.String("b-servers-bin", "", "iosmem binary running B's servers (default -servers-bin)")
	runs := fs.Int("runs", 5, "runs of each build; they alternate A, B, A, B, ...")
	threshold := fs.Float64("threshold-mib", 1, "regression when the whole 95% interval of B-A is above this many MiB")
	thresholdConns := fs.Float64("threshold-conns", 5, "regression when the whole 95% interval of B-A failed, or of B-A dropped, burst connections is above this")
	out := fs.String("out", "iosmem-out", "results directory")
	fs.Parse(args)
	if *a == "" || *b == "" {
		return errors.New("-a and -b are required")
	}
	if *runs < 2 {
		return errors.New("-runs must be at least 2 to estimate an interval")
	}
	var err error
	if rc.tun, err = inheritedUTUN(); err != nil {
		return err
	}
	defer unix.Close(rc.tun)
	if rc.device, err = bootDevice(*device); err != nil {
		return err
	}
	for _, target := range []string{*a, *b} {
		if err := warmUp(rc.device, target); err != nil {
			return err
		}
	}
	sides := []struct {
		label, target, servers string
		results                []runResult
	}{
		{label: "a", target: *a, servers: orDefault(*aServers, rc.serversBin)},
		{label: "b", target: *b, servers: orDefault(*bServers, rc.serversBin)},
	}
	for i := 1; i <= *runs; i++ {
		for k := range sides {
			s := &sides[k]
			cfg := *rc
			cfg.target, cfg.serversBin = s.target, s.servers
			cfg.outDir = filepath.Join(*out, fmt.Sprintf("%s-%d", s.label, i))
			progressf("%s run %d of %d", s.label, i, *runs)
			res, err := measure(cfg)
			if err != nil {
				return fmt.Errorf("%s run %d: %w", s.label, i, err)
			}
			fmt.Printf("%s-%d: %s\n", s.label, i, res.line())
			s.results = append(s.results, res)
		}
	}
	rep := compareResults(sides[0].results, sides[1].results, *threshold, *thresholdConns)
	fmt.Print(rep.text)
	if err := os.WriteFile(filepath.Join(*out, "report.txt"), []byte(rep.text), 0o644); err != nil {
		return err
	}
	if rep.regressed {
		return errors.New("B regresses on A")
	}
	return nil
}

func orDefault(v, def string) string {
	if v == "" {
		return def
	}
	return v
}
