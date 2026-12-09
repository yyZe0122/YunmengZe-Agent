package main

import (
	"encoding/json"
	"errors"
	"io"
	"os"
	"time"
)

type permissionStep struct {
	Frames               []json.RawMessage
	Signal, Gate, Action string
	Read                 int
}

func (f *peer) permissions(promptID json.RawMessage) error {
	for _, step := range f.PermissionSteps {
		for _, frame := range step.Frames {
			if _, err := os.Stdout.Write(append(frame, '\n')); err != nil {
				return err
			}
		}
		if step.Signal != "" {
			if err := record(step.Signal, nil); err != nil {
				return err
			}
		}
		if step.Gate != "" {
			if err := waitPermissionGate(step.Gate); err != nil {
				return err
			}
		}
		for range step.Read {
			if _, err := f.read(); err != nil {
				if err == io.EOF {
					return record("stdin-eof", nil)
				}
				return err
			}
		}
		switch step.Action {
		case "":
		case "end_turn", "cancelled":
			if err := result(promptID, object{"stopReason": step.Action}); err != nil {
				return err
			}
		case "descendant":
			if err := startDescendant(true); err != nil {
				return err
			}
		case "root-exit":
			return nil
		case "eof":
			if err := os.Stdout.Close(); err != nil {
				return err
			}
		case "partial-approval":
			prefix := make([]byte, 32)
			if _, err := io.ReadFull(os.Stdin, prefix); err != nil {
				return err
			}
			if err := record("partial-approval", nil); err != nil {
				return err
			}
			time.Sleep(time.Minute)
			return nil
		default:
			return errors.New("unknown permission fixture action")
		}
	}
	return f.collect()
}

func waitPermissionGate(gate string) error {
	for {
		if _, err := os.Stat("permission-gate-" + gate); err == nil {
			return nil
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		time.Sleep(5 * time.Millisecond)
	}
}
