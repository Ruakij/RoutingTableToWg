package main

import (
	"errors"
	"fmt"
	"maps"
	"net"
	"net/netip"
	"slices"

	"git.ruekov.eu/ruakij/routingtabletowg/lib/reconcile"

	"github.com/vishvananda/netlink"
	"golang.zx2c4.com/wireguard/wgctrl/wgtypes"
)

// wireguard is the part of wgctrl.Client the syncer uses, so tests can replace it.
type wireguard interface {
	Device(name string) (*wgtypes.Device, error)
	ConfigureDevice(name string, cfg wgtypes.Config) error
}

// syncer makes the AllowedIPs of the peers follow the routes of the interface.
//
// Route, link and nexthop updates only tell when to look. Every reconcile lists the routes and the
// peers anew, so lost or reordered route updates cannot leave a stale state.
// It is not safe for concurrent use, the run loop is the only caller.
type syncer struct {
	iface     string
	filter    FilterOptions
	protected reconcile.Set
	wg        wireguard

	// subscribe is replaced in tests
	subscribe func() (<-chan netlink.RouteUpdate, <-chan int, chan struct{}, error)

	// ifindex of the interface at the last reconcile, 0 if it did not exist
	ifindex int

	// known is the last index the interface had. Another one means it was recreated.
	known int

	// managed are the prefixes added or adopted because of a route. Others are
	// never removed. It is kept in memory only.
	managed reconcile.Set

	// started is set once a reconcile of the interface got as far as planning with at
	// least one peer, also if writing failed. Until then the prefixes present already
	// are taken over if a route backs them.
	started bool

	// unresolved is set if the last reconcile left routes without a peer for their gateway
	unresolved bool

	// warned are the warnings logged for the current state, so they are not repeated
	warned map[string]struct{}
}

func newSyncer(iface string, filter FilterOptions, protected reconcile.Set, client wireguard) *syncer {
	return &syncer{
		iface:     iface,
		filter:    filter,
		protected: protected,
		wg:        client,
		subscribe: subscribeChanges,
		managed:   make(reconcile.Set),
	}
}

func (s *syncer) reconcile() error {
	// The interface can be recreated, so it is resolved again every time
	link, err := netlink.LinkByName(s.iface)
	if err != nil {
		s.ifindex = 0
		return fmt.Errorf("couldn't get interface '%s': %w", s.iface, err)
	}
	s.observe(link.Attrs().Index)

	filter, mask := s.filter.routeFilter(s.ifindex)
	routeList, err := netlink.RouteListFiltered(netlink.FAMILY_ALL, filter, mask)
	if err != nil {
		return fmt.Errorf("couldn't get route-entries: %w", err)
	}

	device, err := s.wg.Device(s.iface)
	if err != nil {
		return fmt.Errorf("couldn't get wg-interface '%s': %w", s.iface, err)
	}

	routes, skipped := toRoutes(routeList)
	startup := !s.started
	plan := reconcile.Compute(reconcile.Input{
		Routes:    routes,
		Peers:     toPeers(device),
		Managed:   s.managed,
		Protected: s.protected,
		Startup:   startup,
	})

	// At the start, prefixes with a route are left out as gateway prefixes. The ones
	// not taken over count in a second pass, which also reports what is still unresolved.
	// Without peers the start goes on, so a second pass would repeat without end.
	hasPeers := len(device.Peers) > 0
	again := startup && hasPeers && len(plan.Unresolved) > 0
	s.unresolved = len(plan.Unresolved) > 0
	if again {
		plan.Unresolved = nil
	}
	if err := s.commit(plan, skippedWarnings(skipped), hasPeers); err != nil || !again {
		return err
	}
	return s.reconcile()
}

// commit applies the plan and takes over the resulting state. The notes are
// warnings about what was left out before the plan. hasPeers says whether the plan
// was made for an interface with peers.
func (s *syncer) commit(plan reconcile.Plan, notes []string, hasPeers bool) error {
	// Once there were peers, prefixes that are present are not taken over anymore, also
	// when applying fails: the managed set below covers what the plan took over.
	// Without peers there was nothing to take over yet.
	s.started = s.started || hasPeers

	err := s.apply(plan)
	s.warn(slices.Concat(notes, warnings(plan)))
	if err != nil {
		// It is unknown how far the plan got, so keep what may belong to us
		maps.Copy(s.managed, plan.Managed)
		return err
	}

	s.managed = plan.Managed
	return nil
}

// observe records the index of the interface. Another index than before means the
// interface was recreated, so what was learned about the old one is dropped. The
// prefixes of the new one are not ours, except the ones a route backs, like at the start.
func (s *syncer) observe(index int) {
	s.ifindex = index
	if s.known != 0 && s.known != index {
		logger.Info.Printf("Interface '%s' was recreated, starting over", s.iface)
		s.managed = make(reconcile.Set)
		s.started = false
		s.warned = nil
	}
	s.known = index
}

// apply writes the changes of the plan to the wg-interface.
func (s *syncer) apply(plan reconcile.Plan) error {
	// Adding a prefix to a peer takes it from the one having it. Only the new
	// prefixes are sent, so nothing else on the peer is touched.
	var add wgtypes.Config
	for _, change := range plan.Changes {
		if len(change.Add) == 0 {
			continue
		}
		add.Peers = append(add.Peers, wgtypes.PeerConfig{
			PublicKey:  change.Peer,
			UpdateOnly: true, // never recreate a peer removed in the meantime
			AllowedIPs: toIPNets(change.Add),
		})
	}
	if len(add.Peers) > 0 {
		if err := s.wg.ConfigureDevice(s.iface, add); err != nil {
			return fmt.Errorf("error adding to wg-device '%s': %w", s.iface, err)
		}
		for _, change := range plan.Changes {
			for _, prefix := range change.Add {
				logger.Info.Printf("[+] %s to peer %s", prefix, change.Peer)
			}
		}
	}

	return s.remove(plan.Changes)
}

// maxWriteIPs is the most AllowedIPs wgctrl sends in one netlink message. A bigger
// write is split, which would leave the temporary peer of discard in place in between.
const maxWriteIPs = 256

// remove deletes prefixes from their peers. The peers are read right before, so a
// prefix that has moved to another peer in the meantime stays there.
func (s *syncer) remove(changes []reconcile.Change) error {
	if !slices.ContainsFunc(changes, func(c reconcile.Change) bool { return len(c.Remove) > 0 }) {
		return nil
	}

	device, err := s.wg.Device(s.iface)
	if err != nil {
		return fmt.Errorf("couldn't get wg-interface '%s': %w", s.iface, err)
	}
	current := make(map[wgtypes.Key][]netip.Prefix)
	for _, peer := range toPeers(device) {
		current[peer.Key] = peer.AllowedIPs
	}

	var errs []error
	for _, change := range changes {
		present := slices.DeleteFunc(slices.Clone(change.Remove), func(prefix netip.Prefix) bool {
			return !slices.Contains(current[change.Peer], prefix)
		})
		for chunk := range slices.Chunk(present, maxWriteIPs) {
			if err := s.discard(toIPNets(chunk)); err != nil {
				errs = append(errs, fmt.Errorf("error removing from peer %s of wg-device '%s': %w", change.Peer, s.iface, err))
				break
			}
			for _, prefix := range chunk {
				logger.Info.Printf("[-] %s from peer %s", prefix, change.Peer)
			}
		}
	}
	return errors.Join(errs...)
}

// discard removes AllowedIPs from whichever peer has them.
//
// Replacing the list of that peer would drop the traffic of all its prefixes while
// the kernel refills it. Instead the prefixes are moved to a new peer, which is
// deleted in the same request, so nothing else is touched.
func (s *syncer) discard(allowed []net.IPNet) error {
	key, err := wgtypes.GeneratePrivateKey()
	if err != nil {
		return err
	}
	temp := key.PublicKey()
	drop := wgtypes.PeerConfig{PublicKey: temp, Remove: true}

	err = s.wg.ConfigureDevice(s.iface, wgtypes.Config{Peers: []wgtypes.PeerConfig{
		{PublicKey: temp, AllowedIPs: allowed},
		drop,
	}})
	if err != nil {
		// The kernel stops at the first error, so the peer may be there
		return errors.Join(err, s.wg.ConfigureDevice(s.iface, wgtypes.Config{Peers: []wgtypes.PeerConfig{drop}}))
	}
	return nil
}

// linkChanged tells if the interface is another one than at the last reconcile.
func (s *syncer) linkChanged() bool {
	link, err := netlink.LinkByName(s.iface)
	if err != nil {
		return s.ifindex != 0
	}
	return link.Attrs().Index != s.ifindex
}

// watches tells if a route update may change what the last reconcile did.
func (s *syncer) watches(route netlink.Route) bool {
	if s.ifindex != 0 && route.LinkIndex == s.ifindex {
		return true
	}

	// A route of another interface can replace one of ours without a delete
	dst, ok := routeDst(route)
	_, managed := s.managed[dst]
	return ok && managed
}

// warnings describes what a plan leaves out, in a stable order.
func warnings(plan reconcile.Plan) []string {
	counts := make(map[netip.Addr]int)
	for _, route := range plan.Unresolved {
		counts[route.Gw]++
	}

	var messages []string
	for gw, count := range counts {
		messages = append(messages, fmt.Sprintf("No peer found containing gw-IP '%s', ignoring %d route(s)", gw, count))
	}
	for _, c := range plan.Conflicts {
		messages = append(messages, fmt.Sprintf(
			"Route to %s points to peer %s, but the prefix is on peer %s and not managed by this program, leaving it",
			c.Dst, c.Wanted, c.Present))
	}
	slices.Sort(messages)
	return messages
}

// skippedWarnings describes the routes that were left out because their destination
// cannot be written to WireGuard, once per destination.
func skippedWarnings(skipped []netip.Prefix) []string {
	messages := make([]string, 0, len(skipped))
	for _, prefix := range skipped {
		messages = append(messages, fmt.Sprintf("Ignoring route to %s, WireGuard cannot take an IPv4-mapped IPv6 prefix as AllowedIP", prefix))
	}
	slices.Sort(messages)
	return slices.Compact(messages)
}

// warn logs the messages that were not part of the last call. A condition that
// lasts is logged when it appears, not at every reconcile.
func (s *syncer) warn(messages []string) {
	for _, message := range s.fresh(messages) {
		logger.Warn.Print(message)
	}
}

// fresh returns the messages that were not part of the last call and remembers the current ones.
func (s *syncer) fresh(messages []string) []string {
	var fresh []string
	current := make(map[string]struct{}, len(messages))
	for _, message := range messages {
		current[message] = struct{}{}
		if _, seen := s.warned[message]; !seen {
			fresh = append(fresh, message)
		}
	}
	s.warned = current
	return fresh
}
