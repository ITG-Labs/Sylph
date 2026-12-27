package monitor

import (
	"context"
	"errors"
	"net/netip"
	"os"
)

func init() {
	if err := os.WriteFile("isolated-dns", nil, 0600); err != nil {
		panic(err)
	}
}

func (*Runner) lookupDNS(_ context.Context, network, host string) ([]netip.Addr, error) {
	if network != "ip" || host != "catalog.test." {
		return nil, errors.New("unexpected probe target")
	}
	return []netip.Addr{netip.MustParseAddr("93.184.216.34")}, nil
}
