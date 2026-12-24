package main

import (
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/akayami/runner-orchard/internal/dispatch"
)

func TestDispatchExample(t *testing.T) {
	data, err := os.ReadFile("../../config/dispatch.example.json")
	if err != nil {
		t.Fatal(err)
	}
	dec := json.NewDecoder(strings.NewReader(string(data)))
	dec.DisallowUnknownFields()
	var c dispatch.Config
	if err := dec.Decode(&c); err != nil {
		t.Fatal(err)
	}
	if err := c.Validate(); err != nil {
		t.Fatal(err)
	}
}
