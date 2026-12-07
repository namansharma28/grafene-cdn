package main

import (
	"log"
	"net/http"
	"os"

	"grafene-cdn/internal/cdn"
)

func main() {
	port := os.Getenv("PORT")
	if port == "" {
		port = "8080"
	}
	log.Printf("grafene-cdn listening on :%s", port)
	log.Fatal(http.ListenAndServe(":"+port, cdn.Handler()))
}
