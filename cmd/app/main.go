package main

import (
	"context"
	"fmt"
	"math"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	envChecks "git.ruekov.eu/ruakij/routingtabletowg/lib/environmentchecks"
	ip2Map "git.ruekov.eu/ruakij/routingtabletowg/lib/iproute2mapping"
	"git.ruekov.eu/ruakij/routingtabletowg/lib/reconcile"

	"golang.zx2c4.com/wireguard/wgctrl"
)

var envDefaults = map[string]string{
	"INTERFACE": "wg0",
	// "MANAGE_ALL": "true",

	"FILTER_PROTOCOL": "-1",
	"FILTER_TABLE":    "-1",

	"PERIODIC_SYNC": "-1",
}

func main() {
	// Environment-vars
	envChecks.HandleDefaults(envDefaults)

	iface := os.Getenv("INTERFACE")
	// MANAGE_ALL = os.Getenv("MANAGE_ALL")

	// Check if ip2Map has init-errors
	for _, err := range ip2Map.Errors {
		logger.Warn.Printf("iproute2mapping: %s", err)
	}

	// Parse filter-env-vars
	filterProtocolStr := os.Getenv("FILTER_PROTOCOL")
	filterProtocol, err := parseID(ip2Map.PROTOCOL, filterProtocolStr, math.MaxUint8)
	if err != nil {
		logger.Error.Fatalf("Couldn't read FILTER_PROTOCOL '%s': %s", filterProtocolStr, err)
	}

	filterTableStr := os.Getenv("FILTER_TABLE")
	filterTable, err := parseID(ip2Map.TABLE, filterTableStr, math.MaxUint32)
	if err != nil {
		logger.Error.Fatalf("Couldn't read FILTER_TABLE '%s': %s", filterTableStr, err)
	}

	periodicSyncStr := os.Getenv("PERIODIC_SYNC")
	periodicSync, err := parsePeriodic(periodicSyncStr)
	if err != nil {
		logger.Error.Fatalf("Couldn't read PERIODIC_SYNC '%s': %s", periodicSyncStr, err)
	}

	protectedStr := os.Getenv("PROTECTED_PREFIXES")
	protected, err := reconcile.ParsePrefixes(protectedStr)
	if err != nil {
		logger.Error.Fatalf("Couldn't read PROTECTED_PREFIXES '%s': %s", protectedStr, err)
	}

	// Create filter
	filterOptions := FilterOptions{
		Table:    filterTable,
		Protocol: filterProtocol,
	}

	client, err := wgctrl.New()
	if err != nil {
		logger.Error.Fatalf("Couldn't create wgctl-client: %s", err)
	}
	defer client.Close()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	newSyncer(iface, filterOptions, protected, client).run(ctx, periodicSync)
	logger.Info.Printf("Shutting down")
}

// parseID reads a number or an iproute2 name, -1 selects all.
func parseID(mappingType int, value string, maximum int64) (int, error) {
	id, err := ip2Map.TryGetId(mappingType, value)
	if err != nil {
		return 0, err
	}
	return id, checkRange(id, maximum)
}

// parsePeriodic reads the seconds between periodic syncs, -1 and 0 disable them.
func parsePeriodic(value string) (time.Duration, error) {
	seconds, err := strconv.Atoi(value)
	if err != nil {
		return 0, err
	}
	return time.Duration(seconds) * time.Second, checkRange(seconds, int64(math.MaxInt64/time.Second))
}

// checkRange rejects numbers which would match no route or be taken as another value.
func checkRange(value int, maximum int64) error {
	if value < -1 || int64(value) > maximum {
		return fmt.Errorf("has to be -1 or between 0 and %d", maximum)
	}
	return nil
}
