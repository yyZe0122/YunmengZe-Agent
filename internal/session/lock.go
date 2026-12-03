package session

import (
	"context"
	"errors"
	"os"
	"time"
)

func ioContextErr(ctx context.Context) error {
	if err := context.Cause(ctx); err != nil {
		return err
	}
	if deadline, ok := ctx.Deadline(); ok && !time.Now().Before(deadline) {
		return context.DeadlineExceeded
	}
	return nil
}

func lockIO(ctx context.Context, path string, exclusive bool) (*os.File, error) {
	if err := ioContextErr(ctx); err != nil {
		return nil, err
	}
	file, err := openIOLock(path, exclusive)
	if err != nil {
		return nil, err
	}
	err = tryFileLock(file, exclusive)
	if errors.Is(err, ErrBusy) {
		ticker := time.NewTicker(10 * time.Millisecond)
		defer ticker.Stop()
		for errors.Is(err, ErrBusy) {
			select {
			case <-ctx.Done():
				err = context.Cause(ctx)
			case <-ticker.C:
				if err = ioContextErr(ctx); err == nil {
					err = tryFileLock(file, exclusive)
				}
			}
		}
	}
	if err != nil {
		_ = file.Close()
		return nil, err
	}
	if err := ioContextErr(ctx); err != nil {
		return nil, errors.Join(err, unlockFile(file))
	}
	return file, nil
}
