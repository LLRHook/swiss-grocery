package main

import (
	"log"
	"os"

	"github.com/LLRHook/swiss-grocery/services/api/internal/config"
	"github.com/LLRHook/swiss-grocery/services/api/internal/database"
	"github.com/LLRHook/swiss-grocery/services/api/internal/server"
)

func main() {
	cfg := config.Load()

	db, err := database.Connect(cfg.DatabaseURL)
	if err != nil {
		log.Fatalf("failed to connect to database: %v", err)
	}
	defer db.Close()

	app := server.New(db, server.DefaultOptions())

	port := cfg.Port
	if port == "" {
		port = "8080"
	}

	log.Printf("Starting server on :%s", port)
	if err := app.Listen(":" + port); err != nil {
		log.Fatalf("failed to start server: %v", err)
		os.Exit(1)
	}
}
