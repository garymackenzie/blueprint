// Package scale holds the fleet scale and resync test (#28): many simulated
// sites (internal/sim) against a real hub, proving that every site stays in
// sync, measuring how long each delta takes to be stored, and cutting part
// of the fleet off to prove it resyncs on reconnect.
//
// The helpers here have no build tag and are unit-tested; the scenario needs
// Postgres and runs with the integration tag (see `make scale-test`).
package scale
