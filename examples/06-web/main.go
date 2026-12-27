// Command web is a server that deploys services in the background. A browser
// starts a deploy, watches it, approves its gate, stops it, and resumes it
// later. The runs are the server's own, so it watches and controls each one
// through the *Journal it runs on.
//
// Try it, then open http://127.0.0.1:8080:
//
//	go run .
//
// Close the page in the middle of a deploy, or open it twice: the run goes on,
// and every page shows all of it. Ctrl-C stops the deploys gracefully before the
// server exits, and a second one ends it at once, as a crash would. Start it
// again, and an unfinished deploy is there to resume.
//
// Deploys are simulated: see steps.go. It listens on this machine only, and
// lets in whoever can reach it. A real server knows its users, and gives the
// one who asked as the "who" that Approve and RequestStop record.
//
// To show a run that some other process started, see 07-viewer.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"time"
)

const headerTimeout = 5 * time.Second

func main() {
	dir := flag.String("dir", "deploys", "where the journals are kept")
	addr := flag.String("addr", "127.0.0.1:8080", "where to listen; keep it on this machine")

	flag.Parse()

	if err := serve(*dir, *addr); err != nil {
		fmt.Fprintf(os.Stderr, "web: %v\n", err)
		os.Exit(1)
	}
}

func serve(dir, addr string) error {
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt)
	defer cancel()

	ds, err := openDeploys(dir)
	if err != nil {
		return err
	}

	ln, err := (&net.ListenConfig{}).Listen(ctx, "tcp", addr)
	if err != nil {
		return err
	}

	srv := &http.Server{Handler: handler(ds), ReadHeaderTimeout: headerTimeout}

	go func() {
		<-ctx.Done()
		cancel() // A second Ctrl-C ends the process.

		_ = srv.Close()
	}()

	fmt.Printf("deploying at http://%s, journals in %s\n", ln.Addr(), dir)

	err = srv.Serve(ln)
	if errors.Is(err, http.ErrServerClosed) {
		err = nil
	}

	fmt.Println("stopping the deploys in progress")

	return errors.Join(err, ds.close())
}
