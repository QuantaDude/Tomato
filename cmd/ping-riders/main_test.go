package main

import "testing"

// The pings write presence for accounts with published passwords, so the
// Redis guard accepts only loopback targets, sockets and the compose
// service name, and refuses everything else, look-alikes included.
func TestAllowedRedisHost(t *testing.T) {
	t.Parallel()
	allowed := []string{
		"",                          // an empty host is never remote
		"localhost",                 // the documented local hostname
		"127.0.0.1",                 // loopback
		"127.250.1.9",               // any 127/8 loopback
		"::1",                       // IPv6 loopback
		"redis",                     // the compose service name
		"/var/run/redis/redis.sock", // Unix socket path
		"/tmp/redis.sock",           // socket directory used by the sandbox
	}
	for _, host := range allowed {
		if !allowedRedisHost(host) {
			t.Errorf("allowedRedisHost(%q) = false, want true", host)
		}
	}
	refused := []string{
		"redis.internal.example.com", // remote name
		"redis.evil.example",         // prefix look-alike of the service name
		"10.0.0.5",                   // private-but-remote network
		"8.8.8.8",                    // public IP
		"[::1]",                      // bracketed spelling, not a bare host
		"localsocket",                // bare word that is not a socket path
	}
	for _, host := range refused {
		if allowedRedisHost(host) {
			t.Errorf("allowedRedisHost(%q) = true, want false", host)
		}
	}
}

// The host is taken from the address exactly the way the real connection
// parses it: host:port, bracketed IPv6, or a bare socket path.
func TestCheckRedisHostResolvesLikeTheConnection(t *testing.T) {
	t.Parallel()
	accepted := []string{
		"localhost:6379",        // the documented local spelling
		"127.0.0.1:6379",        // loopback with port
		"[::1]:6379",            // bracketed IPv6 loopback
		"redis:6379",            // the compose service name with port
		"localhost",             // bare hostname, go-redis defaults the port
		"/run/redis/redis.sock", // socket path, no port to split
	}
	for _, addr := range accepted {
		if err := checkRedisHost(addr); err != nil {
			t.Errorf("checkRedisHost(%q) refused: %v", addr, err)
		}
	}
	refused := []string{
		"redis.prod.example:6379", // remote name
		"10.1.2.3:6379",           // remote IP with port
		"redis.evil.example",      // look-alike without a port
	}
	for _, addr := range refused {
		if err := checkRedisHost(addr); err == nil {
			t.Errorf("checkRedisHost(%q) accepted, want refusal", addr)
		}
	}
}
