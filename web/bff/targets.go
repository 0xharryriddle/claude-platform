package main

import (
	"encoding/json"
	"net/http"
)

// serveTargets lists target names and models; URLs and keys stay server-side.
func serveTargets(targets []*target) http.HandlerFunc {
	type view struct {
		Name   string   `json:"name"`
		Models []string `json:"models"`
	}
	list := make([]view, 0, len(targets))
	for _, t := range targets {
		list = append(list, view{t.Name, t.Models})
	}
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-type", "application/json")
		json.NewEncoder(w).Encode(list)
	}
}
