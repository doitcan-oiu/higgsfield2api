//go:build !linux

package service

import (
	"context"
	"errors"
)

func runPoolMode(context.Context, string) error {
	return errors.New("pool-worker requires a Linux container")
}
