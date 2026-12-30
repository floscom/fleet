// Command gen writes prices.json, the built-in price table, from what the
// AI CLI lists now. Run it with `go generate ./internal/pricing`.
package main

import (
	"context"
	"encoding/json"
	"log"
	"os"
	"time"

	"fleet/internal/pricing"
)

func main() {
	out, err := pricing.List(context.Background())
	if err != nil {
		log.Fatalf("ai models --json: %v", err)
	}
	t, err := pricing.Parse(out, time.Now())
	if err != nil {
		log.Fatal(err)
	}
	b, err := json.MarshalIndent(t, "", " ")
	if err != nil {
		log.Fatal(err)
	}
	if err := os.WriteFile("prices.json", append(b, '\n'), 0o644); err != nil {
		log.Fatal(err)
	}
}
