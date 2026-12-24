package main

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/akayami/runner-orchard/internal/hostagent"
)

func agentCommand(ctx context.Context, dec *json.Decoder) error {
	var c hostagent.Config
	if err := dec.Decode(&c); err != nil {
		return fmt.Errorf("invalid agent configuration: %w", err)
	}
	a, err := hostagent.New(c)
	if err != nil {
		return fmt.Errorf("invalid agent configuration: %w", err)
	}
	return a.Run(ctx)
}
