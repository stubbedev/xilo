package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/stubbedev/fsd"
)

const watchSettle = 100 * time.Millisecond

func watchStore(ctx context.Context, storeDir string, on storeEvents) (err error) {
	w, err := fsd.New(
		fsd.WithBaseDir(storeDir),
		fsd.WithPaths("*.lock"),
		fsd.WithKinds(fsd.Create, fsd.Delete),
	)
	if err != nil {
		return fmt.Errorf("watch %s: %w", storeDir, err)
	}
	defer func() { err = errors.Join(err, w.Close()) }()

	lister, err := openStoreLister(storeDir)
	if err != nil {
		return err
	}
	defer lister.close()
	scan, err := newStoreScan(storeDir)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, scan.Close()) }()
	if err := lister.list(scan, on.valid); err != nil {
		return err
	}
	on.watching()

	handleError := func(err error) error {
		if errors.Is(err, fsd.ErrOverflow) {
			fmt.Fprintf(os.Stderr, "xilo watch: the kernel queue for %s overflowed; rescanning the store for what it dropped\n", storeDir)
			return nil
		}
		return fmt.Errorf("watch %s: %w", storeDir, err)
	}

	for {
		select {
		case <-ctx.Done():
			return nil
		case err := <-w.Errors():
			if err := handleError(err); err != nil {
				return err
			}
		case <-w.Events():
		}

		timer := time.NewTimer(watchSettle)
		settled := false
		for !settled {
			select {
			case <-ctx.Done():
				timer.Stop()
				return nil
			case err := <-w.Errors():
				if err := handleError(err); err != nil {
					timer.Stop()
					return err
				}
			case <-w.Events():
			case <-timer.C:
				settled = true
			}
		}

		start := time.Now()
		if err := lister.list(scan, on.valid); err != nil {
			return err
		}
		on.through(start)
	}
}
