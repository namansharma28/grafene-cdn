package handler

import (
	"net/http"

	"grafene-cdn/internal/cdn"
)

// Handler is the Vercel Go Serverless Function entrypoint.
func Handler(w http.ResponseWriter, r *http.Request) {
	cdn.Handler().ServeHTTP(w, r)
}
