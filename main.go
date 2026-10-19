// pgpeek is a small local web UI for PostgreSQL (including Neon).
package main

import (
	"context"
	"fmt"
	"log"
	"os"
	"time"
)

func main() {
	url := os.Getenv("DATABASE_URL")
	if len(os.Args) > 1 {
		url = os.Args[1]
	}
	if url == "" {
		log.Fatal("usage: pgpeek <database url>")
	}
	db, err := openDB(context.Background(), url, 30*time.Second)
	if err != nil {
		log.Fatalf("cannot connect: %v", err)
	}
	defer db.Close()
	fmt.Println("connected to", db.name)
}
