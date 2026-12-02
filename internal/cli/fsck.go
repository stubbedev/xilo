package cli

import (
	"context"
	"errors"
	"fmt"

	"github.com/spf13/cobra"

	"github.com/stubbedev/xilo/internal/fsck"
	"github.com/stubbedev/xilo/internal/storage"
	"github.com/stubbedev/xilo/internal/store"
)

func fsckCmd() *cobra.Command {
	var repair, content bool
	c := &cobra.Command{
		Use:   "fsck",
		Short: "Verify chunk rows against stored blobs (and paths against chunks)",
		Long: "Verify the metadata database against the chunk store.\n\n" +
			"Detects the states normal operation can't heal: a chunk row whose blob is\n" +
			"missing or corrupt (crash, disk damage) is trusted by dedup forever and\n" +
			"breaks every NAR that references it. --content re-hashes every blob\n" +
			"(slow, reads all data); the default checks existence only.\n" +
			"--repair drops bad chunk rows and the paths referencing them, so the\n" +
			"next push re-uploads the data.\n\n" +
			"The server runs the same check on its own schedule once fsck.interval is set.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, db, err := openDB()
			if err != nil {
				return err
			}
			defer db.Close()
			sts, err := openStorages(cfg)
			if err != nil {
				return err
			}
			return runFsck(cmd.Context(), cmd, db, sts, content, repair)
		},
	}
	c.Flags().BoolVar(&content, "content", false, "re-hash every blob against its chunk hash (reads all data)")
	c.Flags().BoolVar(&repair, "repair", false, "drop bad chunk rows + broken paths so a re-push heals them")
	return c
}

func runFsck(ctx context.Context, cmd *cobra.Command, db *store.DB, sts map[string]storage.Storage, content, repair bool) error {
	out := cmd.OutOrStdout()
	res, err := fsck.Run(ctx, db, sts, fsck.Sweep{
		Content: content,
		Repair:  repair,
		Workers: 4,
		Progress: func(b fsck.Bad) {
			if errors.Is(b.Cause, fsck.ErrMissing) {
				fmt.Fprintf(out, "MISSING BLOB %s (%s in %s)\n", b.Hash, b.Key, b.Storage)
				return
			}
			fmt.Fprintf(out, "CORRUPT BLOB %s: %v\n", b.Hash, b.Cause)
		},
	})
	if err != nil {
		return err
	}
	for _, p := range res.Broken {
		fmt.Fprintf(out, "BROKEN PATH %s (references missing/corrupt chunks)\n", p.StorePath)
	}
	switch {
	case len(res.Bad) == 0 && len(res.Broken) == 0:
		fmt.Fprintf(out, "fsck: %d chunks OK, all path references intact\n", res.Checked)
		return nil
	case !res.Repaired:
		return fmt.Errorf("fsck: %d bad chunks, %d broken paths (run with --repair to heal)", len(res.Bad), len(res.Broken))
	default:
		fmt.Fprintf(out, "fsck: repaired — dropped %d chunk rows and %d paths (re-push to restore)\n", len(res.Bad), len(res.Broken))
		return nil
	}
}
