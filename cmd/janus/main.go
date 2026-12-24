package main

import (
	"log/slog"
	"os"

	"github.com/DonalGeraghty/janus-api/internal/app"
)

func main() {
	if err := app.Run(); err != nil {
		slog.Error("Janus stopped", "error", err)
		os.Exit(1)
	}
}
