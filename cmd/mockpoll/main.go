package main

import (
	"flag"
	"log"
	"net/http"
	"time"

	"github.com/soumik43/match-aggregator/internal/mock"
)

func main() {
	addr := flag.String("addr", ":8081", "HTTP listen address")
	auto := flag.Duration("auto", 0, "advance one step this often; 0 means only POST /provider/control/next advances")
	flag.Parse()

	ps := mock.NewPollServer(log.Printf)
	if *auto > 0 {
		go func() {
			for range time.Tick(*auto) {
				if _, moved := ps.Next(); !moved {
					log.Print("last step reached; staying on it")
					return
				}
			}
		}()
	}
	log.Printf("provider B mock listening on %s", *addr)
	log.Fatal(http.ListenAndServe(*addr, ps))
}
