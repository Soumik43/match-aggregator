package main

import (
	"context"
	"flag"
	"log"
	"os/signal"
	"syscall"
	"time"

	"github.com/soumik43/match-aggregator/internal/mock"
)

func main() {
	url := flag.String("url", "http://localhost:8080/webhooks/provider-a", "aggregator webhook URL")
	interval := flag.Duration("interval", time.Second, "pause between deliveries and between resends")
	flag.Parse()

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	log.Printf("sending the push scenario to %s", *url)
	if err := mock.SendPush(ctx, *url, *interval, log.Printf); err != nil {
		log.Fatal(err)
	}
	log.Print("push scenario complete")
}
