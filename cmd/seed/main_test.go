package main

import "testing"

// The seed's database host must stay local: the development passwords are
// published, so the guard accepts only loopback targets, sockets and the
// compose service name, and refuses everything else — including
// look-alikes.
func TestAllowedSeedHost(t *testing.T) {
	t.Parallel()
	allowed := []string{
		"",                    // pgx defaults to a local socket
		"localhost",           // the documented local hostname
		"127.0.0.1",           // loopback
		"127.250.1.9",         // any 127/8 loopback
		"::1",                 // IPv6 loopback
		"postgres",            // the compose service name
		"/var/run/postgresql", // Unix socket path
		"/tmp",                // socket directory used by the sandbox
	}
	for _, host := range allowed {
		if !allowedSeedHost(host) {
			t.Errorf("allowedSeedHost(%q) = false, want true", host)
		}
	}
	refused := []string{
		"db.internal.example.com", // remote name
		"postgres.evil.example",   // prefix look-alike of the service name
		"10.0.0.5",                // private-but-remote network
		"8.8.8.8",                 // public IP
		"[::1]",                   // bracketed spelling, not a bare host
		"localsocket",             // bare word that is not a socket path
	}
	for _, host := range refused {
		if allowedSeedHost(host) {
			t.Errorf("allowedSeedHost(%q) = true, want false", host)
		}
	}
}

// The host is resolved exactly the way the real connection resolves it, for
// both URL and DSN forms.
func TestCheckSeedHostResolvesLikeTheConnection(t *testing.T) {
	t.Parallel()
	if err := checkSeedHost("postgres://tomato:tomato@127.0.0.1:5433/tomato?sslmode=disable"); err != nil {
		t.Fatalf("loopback URL refused: %v", err)
	}
	if err := checkSeedHost("postgres://tomato:tomato@db.prod.example:5432/tomato"); err == nil {
		t.Fatal("remote URL accepted")
	}
	if err := checkSeedHost("host=10.1.2.3 user=tomato"); err == nil {
		t.Fatal("remote DSN accepted")
	}
	if err := checkSeedHost("host=/tmp user=tomato"); err != nil {
		t.Fatalf("socket DSN refused: %v", err)
	}
}
