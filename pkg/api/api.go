package api

import (
	"net/http"

	"github.com/fako1024/btscale/pkg/scale"
)

// API denotes a REST API for a scale
type API struct {
	scale scale.Scale
}

// New instantiates a new API
func New(s scale.Scale, endpoint string) *API {

	api := API{
		scale: s,
	}

	// Setup routes
	http.HandleFunc("/toggle_buzzer", api.handleToggleBuzzer())

	// Start to listen in goroutine
	go func() {
		if err := http.ListenAndServe(endpoint, nil); err != http.ErrServerClosed {
			panic(err)
		}
	}()

	return &api
}

func (api *API) handleToggleBuzzer() func(w http.ResponseWriter, r *http.Request) {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if err := api.scale.ToggleBuzzingOnTouch(); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusOK)
	}
}
