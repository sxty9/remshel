// Command remsheld is the remshel service daemon: it serves a browser terminal under
// /api/services/remshel/ that bridges a WebSocket to a login shell running AS the
// authenticated holistic user, confined to that user's own OS rights. It validates the
// shared holistic session (a signed JWT in the h_access cookie) without any RPC to the
// holistic backend. It runs unprivileged and escalates only via the narrow sudo +
// remshel-login wrapper to drop into the target user's shell.
package main

import (
	"context"
	"flag"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"remshel/internal/api"
	"remshel/internal/auth"
	"remshel/internal/shell"
)

func main() {
	listen := flag.String("listen", "127.0.0.1:8774", "address to listen on")
	flag.Parse()

	secret, err := auth.LoadSecret()
	if err != nil {
		log.Fatalf("remsheld: %v", err)
	}
	// Admin = membership in this group (the single Linux source of truth). The systemd
	// unit sets REMSHEL_ADMIN_GROUP; the verifier defaults to "sudo" when it is empty.
	v := auth.NewVerifier(secret, os.Getenv("REMSHEL_ADMIN_GROUP"))

	// The manager owns every live shell session. Sessions outlive their WebSocket (so the
	// dashboard can have tabs, and keep them across a service switch) but never outlive the
	// daemon: a shell must not run on without the recorder that is auditing it.
	mgr := shell.NewManager(stateDir())

	// The registry owns every HOSTED session: one another holistic service is running and
	// remshel shows — watched by whoever holds the right that service named, written into by
	// whoever holds its second one. Their records outlive the daemon, so a finished session
	// stays readable; the live sessions do not, for the same reason shells do not.
	// v.MayHold is how the registry re-reads a watcher's right while they are watching: a right
	// taken away has to end the watching, not merely refuse the next attach.
	hosted := shell.NewHostedRegistry(stateDir(), v.MayHold)

	// Providers authenticate as SERVICES, with a shared secret rather than a user session. An
	// instance that configures none simply serves shells: the hosted surface stays shut, and
	// says so, rather than standing open.
	provSecret, err := auth.LoadProviderSecret()
	if err != nil {
		log.Fatalf("remsheld: provider secret: %v", err)
	}
	prov := auth.NewProviderAuth(provSecret)
	if !prov.Configured() {
		log.Print("remsheld: no provider secret configured — hosted sessions are disabled")
	}

	srv := &http.Server{
		Handler:           api.New(v, mgr, hosted, prov).Handler(),
		ReadHeaderTimeout: 5 * time.Second,
	}

	// Bind synchronously so an "address in use" surfaces here, not in a goroutine.
	ln, err := net.Listen("tcp", *listen)
	if err != nil {
		log.Fatalf("remsheld: listen %s: %v", *listen, err)
	}
	go func() {
		log.Printf("remsheld listening on %s", *listen)
		if err := srv.Serve(ln); err != nil && err != http.ErrServerClosed {
			log.Fatalf("remsheld: %v", err)
		}
	}()

	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGINT, syscall.SIGTERM)
	<-stop

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = srv.Shutdown(ctx)
	// Shutdown does not touch hijacked connections, so it closes no WebSocket and ends no
	// shell. The manager does both, and gives every transcript its end marker.
	mgr.Shutdown()
	// Hosted sessions end here too — their providers keep running, they merely lose the window.
	hosted.Shutdown()
	log.Print("remsheld stopped")
}

// stateDir is where the audit transcripts live: the systemd StateDirectory
// (/var/lib/remshel), owned by the service account and unreadable to session users.
func stateDir() string {
	dir := os.Getenv("STATE_DIRECTORY")
	if dir == "" {
		dir = "/var/lib/remshel"
	}
	if i := strings.IndexByte(dir, ':'); i >= 0 { // systemd may pass a colon-list
		dir = dir[:i]
	}
	return dir
}
