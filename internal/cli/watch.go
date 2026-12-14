//go:build linux || darwin

package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"github.com/stubbedev/xilo/internal/narinfo"
	"github.com/stubbedev/xilo/internal/push"
)

// watchCmd auto-pushes newly-built store paths. Mirrors `attic watch-store`:
// Nix drops a `.lock` file in /nix/store while realising a path and removes it
// when the path becomes valid. watchStore is per platform, on the stdlib
// syscalls directly: inotify reports each lock-file deletion (watch_linux.go),
// kqueue only that the directory changed, so the store is rescanned
// (watch_darwin.go, watchscan.go).
func abortOnSecondSignal(stopCtx context.Context) (context.Context, context.CancelFunc) {
	abortCtx, abort := context.WithCancelCause(context.WithoutCancel(stopCtx))
	sigs := make(chan os.Signal, 2)
	signal.Notify(sigs, os.Interrupt, syscall.SIGTERM)
	seen := 0
	if stopCtx.Err() != nil {
		seen = 1
	}
	go func() {
		defer signal.Stop(sigs)
		for {
			select {
			case <-sigs:
				seen++
				if seen == 1 {
					fmt.Fprintln(os.Stderr, "xilo watch: stopping; pushing what is queued (signal again to abort)")
					continue
				}
				abort(errors.New("aborted by a second signal"))
				return
			case <-abortCtx.Done():
				return
			}
		}
	}()
	return abortCtx, func() { abort(context.Canceled) }
}

func watchCmd() *cobra.Command {
	var url, token, storeDir string
	var catchUpOn bool
	c := &cobra.Command{
		Use:   "watch <account>/<cache>",
		Short: "Watch the Nix store and auto-push newly-built paths (Linux, macOS)",
		Long: `Watch the Nix store and push every path that becomes valid while the watcher runs.

With --catch-up the watcher also pushes what became valid while it was stopped:
it keeps a checkpoint per server, cache and store under xilo's cache directory,
and on start pushes every store path registered since that checkpoint before
carrying on. The checkpoint only moves forward once everything found up to it
has been pushed, so paths from a failed or interrupted run are retried by the
next one. The first run with --catch-up has no checkpoint: it starts one and
pushes nothing built before it, so turning the flag on never uploads the whole
store.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) (err error) {
			url, token = resolveServer(url, token)
			if url == "" {
				return errNoServer
			}
			cache, err := resolveRef(url, token, args[0])
			if err != nil {
				return err
			}
			cl := push.NewClient(url, cache, token, 0)
			cl.Quiet = true
			pushCtx, abort := abortOnSecondSignal(cmd.Context())
			defer abort()
			roots, err := push.NewGCRoots()
			if err != nil {
				return err
			}
			defer func() { err = errors.Join(err, roots.Close()) }()
			var resume resumer = liveOnly{}
			if catchUpOn {
				checkpoint, err := openCheckpoint(url, cache, storeDir)
				if err != nil {
					return err
				}
				resume = catchUp{storeDir: storeDir, checkpoint: checkpoint, list: listStore, now: time.Now, log: os.Stderr}
			}
			w := storeWatch{storeDir: storeDir, watch: watchStore, roots: roots, push: cl.Push, resume: resume, watching: func() {
				fmt.Printf("watching %s → pushing to %s\n", storeDir, cache)
			}}
			return w.run(cmd.Context(), pushCtx)
		},
	}
	c.Flags().StringVar(&url, "url", "", "server base URL (env XILO_URL / saved login)")
	c.Flags().StringVar(&token, "token", "", "push token (env XILO_TOKEN / saved login)")
	c.Flags().StringVar(&storeDir, "store", "/nix/store", "Nix store directory to watch")
	c.Flags().BoolVar(&catchUpOn, "catch-up", false, "also push store paths registered since the last checkpoint, i.e. while the watcher was stopped")
	return c
}

const lockSuffix = ".lock"

func wakeOnDone(ctx context.Context, storeDir string, wake func() error) (stop func()) {
	woken := make(chan struct{})
	stopWake := context.AfterFunc(ctx, func() {
		defer close(woken)
		if err := wake(); err != nil {
			panic(fmt.Sprintf("xilo watch: wake the watcher of %s: %v", storeDir, err))
		}
	})
	return func() {
		if !stopWake() {
			<-woken
		}
	}
}

func storePath(storeDir, base string) (string, bool) {
	if !narinfo.ValidStoreName(base) {
		return "", false
	}
	if strings.HasSuffix(base, ".drv") || strings.HasSuffix(base, "-source") {
		return "", false
	}
	return storeDir + "/" + base, true
}
