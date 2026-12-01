package httptransport

import (
	"net/http"

	"github.com/crashloop-backoff/FlashGate-High-Concurrency-Flash-Sale-Inventory-Engine/web"
)

// SimulatorHandler serves the embedded Ticket War Simulator HTML page.
func SimulatorHandler(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(web.SimulatorHTML)
}

// InfoHandler returns lightweight runtime metadata such as active storage mode.
func InfoHandler(storageMode string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{
			"storage_mode": storageMode,
		})
	}
}
