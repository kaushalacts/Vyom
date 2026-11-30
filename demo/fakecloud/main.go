// Command fakecloud is an offline stand-in for Akamai's Reporting API and an
// Azure Blob container, serving a deterministic retail dataset so Vyom can be
// demonstrated without accounts, credentials or network access.
//
//	go run ./demo/fakecloud
//
// It is for demos only: it holds everything in memory, checks Akamai request
// signatures but not Azure ones, and listens on loopback addresses only.
// demo/run.sh starts it and sets Vyom up against it; see demo/README.md.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"
)

func main() {
	akamaiAddr := flag.String("akamai", "127.0.0.1:18081", "listen address for the fake Akamai Reporting API")
	azureAddr := flag.String("azure", "127.0.0.1:18082", "listen address for the fake Azure Blob service")
	summary := flag.Bool("summary", false, "print the dataset's headline numbers and exit")
	flag.Parse()
	log.SetFlags(0)
	log.SetPrefix("fakecloud: ")

	for _, addr := range []string{*akamaiAddr, *azureAddr} {
		host, _, err := net.SplitHostPort(addr)
		if ip := net.ParseIP(host); err != nil || ip == nil || !ip.IsLoopback() {
			log.Fatalf("%s: listen on a loopback address only", addr)
		}
	}

	start := time.Now()
	ds, err := buildDataset(time.Now().UTC())
	if err != nil {
		log.Fatal(err)
	}
	var stored int
	for _, o := range ds.objects {
		stored += len(o.data)
	}
	log.Printf("generated %d images (%.1f MB) in %v; carousel launched %s",
		len(ds.objects), float64(stored)/1e6, time.Since(start).Round(time.Millisecond), ds.launch.Format("2006-01-02"))

	if *summary {
		printSummary(ds)
		return
	}

	servers := []*http.Server{
		{Addr: *akamaiAddr, Handler: &akamai{ds: ds}, ReadHeaderTimeout: 10 * time.Second},
		{Addr: *azureAddr, Handler: newAzure(ds.objects), ReadHeaderTimeout: 10 * time.Second},
	}
	errc := make(chan error, len(servers))
	for _, s := range servers {
		ln, err := net.Listen("tcp", s.Addr)
		if err != nil {
			log.Fatal(err)
		}
		go func() { errc <- s.Serve(ln) }()
	}
	fmt.Printf("akamai http://%s\nazure http://%s/%s\nready\n", *akamaiAddr, *azureAddr, fakeAccount)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	select {
	case <-ctx.Done():
	case err := <-errc:
		if !errors.Is(err, http.ErrServerClosed) {
			log.Print(err)
		}
	}
	shutdown, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	for _, s := range servers {
		_ = s.Shutdown(shutdown)
	}
}

// printSummary prints the numbers a talk quotes, for rehearsal.
func printSummary(ds *dataset) {
	month := func(from time.Time) (bytes, hits float64) {
		to := from.AddDate(0, 0, 30)
		for _, t := range ds.traffic {
			h := ds.hitsIn(t, from, to)
			bytes += h * t.bytesPerHit
			hits += h
		}
		return
	}
	bb, bh := month(ds.launch.AddDate(0, 0, -30))
	ab, ah := month(ds.launch)
	fmt.Printf("month before launch: %5.1f TB, %6.1fM requests\n", bb/1e12, bh/1e6)
	fmt.Printf("month after launch:  %5.1f TB, %6.1fM requests\n", ab/1e12, ah/1e6)
	fmt.Println("\nheadline URLs, month after launch:")
	for _, t := range ds.traffic {
		for _, k := range []string{"bestseller-01.jpg", "bestseller-40.jpg", "summer-lookbook-original.jpg", "winter-sale-banner.png", "discontinued-01.jpg"} {
			if strings.HasSuffix(t.url, k) {
				h := ds.hitsIn(t, ds.launch, ds.launch.AddDate(0, 0, 30))
				fmt.Printf("  %-62s %8.0f KB x %9.0f requests = %8.1f GB\n", t.url, t.bytesPerHit/1e3, h, h*t.bytesPerHit/1e9)
			}
		}
	}
}
