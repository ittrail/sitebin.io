//go:build !linux

package snapshots

import "context"

func setQuota(context.Context, string, string, quotaRequest) error { return ErrNoQuota }

func limitedSites(context.Context, string) ([]string, error) { return nil, ErrNoQuota }
