package main

import (
	"context"
	"errors"
	"syscall"
	"time"

	"github.com/vishvananda/netlink"
	"github.com/vishvananda/netlink/nl"
	"golang.org/x/sys/unix"
)

const (
	// debounce coalesces bursts of route updates into one reconcile
	debounce = 250 * time.Millisecond

	minBackoff = time.Second
	maxBackoff = 30 * time.Second

	// Receive buffer of the subscription, so bursts of route updates (e.g. a
	// full table being loaded) do not overflow it while a reconcile is running.
	// An overflow closes the subscription.
	subscribeBufferSize = 4 << 20
	updatesQueueSize    = 4096
)

// backoff doubles the delay on every failure up to maxBackoff.
type backoff time.Duration

func (b *backoff) next() time.Duration {
	d := min(max(time.Duration(*b)*2, minBackoff), maxBackoff)
	*b = backoff(d)
	return d
}

func (b *backoff) reset() { *b = 0 }

// subscribeRoutes subscribes to route updates. Closing done ends the subscription.
func subscribeRoutes() (<-chan netlink.RouteUpdate, chan struct{}, error) {
	updates, done, err := subscribeRoutesWith(true)
	if errors.Is(err, unix.EPERM) {
		// SO_RCVBUFFORCE needs CAP_NET_ADMIN in the initial user namespace, SO_RCVBUF does not
		return subscribeRoutesWith(false)
	}
	return updates, done, err
}

func subscribeRoutesWith(forceBufferSize bool) (<-chan netlink.RouteUpdate, chan struct{}, error) {
	updates := make(chan netlink.RouteUpdate, updatesQueueSize)
	done := make(chan struct{})

	err := netlink.RouteSubscribeWithOptions(updates, done, netlink.RouteSubscribeOptions{
		ErrorCallback: func(err error) {
			select {
			case <-done: // closing the socket makes the receive fail
			default:
				logger.Warn.Printf("Route-subscription: %s", err)
			}
		},
		ReceiveBufferSize:      subscribeBufferSize,
		ReceiveBufferForceSize: forceBufferSize,
	})
	if err != nil {
		close(done)
		return nil, nil, err
	}
	return updates, done, nil
}

// subscribeChanges subscribes to everything that can change the routes: the route
// updates and the changes which remove routes without one, see subscribeLinks.
// Closing done ends the subscription.
func subscribeChanges() (<-chan netlink.RouteUpdate, <-chan int, chan struct{}, error) {
	routes, done, err := subscribeRoutes()
	if err != nil {
		return nil, nil, nil, err
	}
	links, err := subscribeLinks(done)
	if err != nil {
		close(done)
		return nil, nil, nil, err
	}
	return routes, links, done, nil
}

// subscribeLinks subscribes to changes of links and nexthop objects. The kernel
// removes IPv4 routes when a link goes down or a nexthop is deleted and sends no
// route update for them. The channel gets the index of the changed link, for a
// nexthop the one of its link and 0 if there is no single one. It is closed when
// the subscription ends, closing done does that.
func subscribeLinks(done <-chan struct{}) (<-chan int, error) {
	socket, err := nl.Subscribe(unix.NETLINK_ROUTE, unix.RTNLGRP_LINK, unix.RTNLGRP_NEXTHOP)
	if err != nil {
		return nil, err
	}
	if err := socket.SetReceiveBufferSize(subscribeBufferSize, false); err != nil {
		socket.Close()
		return nil, err
	}
	go func() {
		<-done
		socket.Close()
	}()

	changes := make(chan int, updatesQueueSize)
	go func() {
		defer close(changes)
		for {
			messages, from, err := socket.Receive()
			if err != nil {
				select {
				case <-done: // closing the socket makes the receive fail
				default:
					logger.Warn.Printf("Link-subscription: %s", err)
				}
				return
			}
			if from.Pid != nl.PidKernel {
				continue
			}

			for _, message := range messages {
				var index int
				switch message.Header.Type {
				case unix.RTM_NEWLINK, unix.RTM_DELLINK:
					index = int(nl.DeserializeIfInfomsg(message.Data).Index)
				case unix.RTM_NEWNEXTHOP, unix.RTM_DELNEXTHOP:
					index = nexthopLink(message)
				default:
					continue
				}
				select {
				case changes <- index:
				case <-done:
					return
				}
			}
		}
	}()
	return changes, nil
}

// nexthopLink returns the index of the link of a nexthop object. It is 0 for a
// group, which has none, and for a replaced object, which may have been on
// another link before without a route update telling.
func nexthopLink(message syscall.NetlinkMessage) int {
	if message.Header.Flags&unix.NLM_F_REPLACE != 0 || len(message.Data) < unix.SizeofNhmsg {
		return 0
	}
	attributes, err := nl.ParseRouteAttr(message.Data[unix.SizeofNhmsg:])
	if err != nil {
		return 0
	}
	for _, attribute := range attributes {
		if attribute.Attr.Type == unix.NHA_OIF && len(attribute.Value) >= 4 {
			return int(nl.NativeEndian().Uint32(attribute.Value))
		}
	}
	return 0
}

// run reconciles until the context ends. A reconcile happens
//   - after route updates of the interface, debounced,
//   - after changes of the interface or of its nexthop objects, debounced,
//   - every periodic if it is set,
//   - after (re)subscribing, as updates may have been missed,
//   - after a failure, with backoff,
//   - while routes are without a peer for their gateway, with backoff.
func (s *syncer) run(ctx context.Context, periodic time.Duration) {
	var ticks <-chan time.Time
	if periodic > 0 {
		ticker := time.NewTicker(periodic)
		defer ticker.Stop()
		ticks = ticker.C
	}

	var (
		updates <-chan netlink.RouteUpdate // nil without subscription
		links   <-chan int
		done    chan struct{}

		// dirty: the state has to be reconciled
		// recheck: updates of other interfaces came in, one of them may be a recreated interface
		// armed: the work timer is running
		dirty, recheck, armed = true, false, true

		reconcileBackoff, subscribeBackoff, peerBackoff backoff

		// Changes of the peers send no event, so this is pending while routes wait for one
		peerRetry <-chan time.Time
		// index of the interface at the last successful reconcile
		synced int
	)
	work := time.NewTimer(0)
	resubscribe := time.NewTimer(0)

	arm := func() {
		if !armed {
			work.Reset(debounce)
			armed = true
		}
	}
	trigger := func() {
		dirty = true
		arm()
	}
	unsubscribe := func() {
		if done != nil {
			close(done)
		}
		updates, links, done = nil, nil, nil
	}
	defer unsubscribe()
	lost := func() {
		unsubscribe()
		delay := subscribeBackoff.next()
		logger.Warn.Printf("Route-subscription closed, resubscribing in %s", delay)
		resubscribe.Reset(delay)
	}
	changed := func(ours bool) {
		// A returning interface does not wait for the rest of the backoff
		if reconcileBackoff != 0 && s.ifindex == 0 && s.linkChanged() {
			reconcileBackoff.reset()
			work.Reset(debounce)
			armed = true
		}
		if ours {
			trigger()
		} else {
			recheck = true
			arm()
		}
	}

	for {
		select {
		case <-ctx.Done():
			return

		case <-resubscribe.C:
			var err error
			updates, links, done, err = s.subscribe()
			if err != nil {
				delay := subscribeBackoff.next()
				logger.Error.Printf("Couldn't subscribe to route-changes, retrying in %s: %s", delay, err)
				resubscribe.Reset(delay)
				continue
			}
			subscribeBackoff.reset()
			trigger()

		case update, ok := <-updates:
			if !ok {
				lost()
				continue
			}
			changed(s.watches(update.Route))

		case index, ok := <-links:
			if !ok {
				lost()
				continue
			}
			changed(index == 0 || index == s.ifindex)

		case <-peerRetry:
			peerRetry = nil
			trigger()

		case <-ticks:
			logger.Info.Printf("Periodically syncing all routes")
			trigger()

		case <-work.C:
			armed = false
			if recheck && s.linkChanged() {
				dirty = true
			}
			recheck = false
			if !dirty {
				continue
			}

			if err := s.reconcile(); err != nil {
				delay := reconcileBackoff.next()
				logger.Error.Printf("Sync failed, retrying in %s: %s", delay, err)
				work.Reset(delay)
				armed = true
				continue
			}
			dirty = false
			reconcileBackoff.reset()

			// A new interface usually gets its peers soon after it appears
			if !s.unresolved || s.ifindex != synced {
				peerRetry = nil
				peerBackoff.reset()
			}
			synced = s.ifindex
			// Syncs for other reasons do not postpone a pending retry
			if s.unresolved && peerRetry == nil {
				peerRetry = time.After(peerBackoff.next())
			}
		}
	}
}
