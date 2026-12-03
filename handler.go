package raknet

import (
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"github.com/helix-bedrock/raknet/internal/message"
)

type connectionHandler interface {
	handle(conn *Conn, b []byte) (handled bool, err error)
	close(conn *Conn)
	log() *slog.Logger
}

type listenerConnectionHandler struct {
	l            *Listener
	cookieSalt   *atomic.Uint64
	previousSalt *atomic.Uint64
	// versions remembers non-current RakNet protocols between requests 1 and 2.
	versions *versionTable
}

var (
	errUnexpectedCRA = errors.New("unexpected CONNECTION_REQUEST_ACCEPTED packet")
)

func (h listenerConnectionHandler) log() *slog.Logger {
	return h.l.conf.ErrorLog
}

func (h listenerConnectionHandler) close(conn *Conn) {
	h.l.connections.Delete(resolve(conn.raddr))
}

// cookie calculates a cookie for the net.Addr passed. It is calculated as a
// hash of the random cookie salt and the address.
func (h listenerConnectionHandler) cookie(addr net.Addr, salt uint64) uint32 {
	if h.l.conf.DisableCookies {
		return 0
	}
	b := make([]byte, 10, 26)
	binary.LittleEndian.PutUint64(b, salt)
	if udp, ok := addr.(*net.UDPAddr); ok {
		binary.LittleEndian.PutUint16(b[8:], uint16(udp.Port))
		b = append(b, udp.IP...)
	} else {
		// Non-UDP address (custom listener): hash its string form so cookies
		// stay deterministic per address instead of dereferencing a nil *UDPAddr.
		b = append(b, addr.String()...)
	}
	// The hash must hide the salt: with one like CRC32, the cookie sent to one
	// address gives away those of all others, and with them connections from
	// made up addresses.
	sum := sha256.Sum256(b)
	return binary.LittleEndian.Uint32(sum[:])
}

func (h listenerConnectionHandler) handleUnconnected(b []byte, addr net.Addr) error {
	if l := h.l.hooks.offline.get(); l != nil {
		e := &OfflineEvent{Addr: addr, ID: b[0], Data: b}
		if runVerdict(h.l.conf.ErrorLog, e, l) == Drop {
			return nil
		}
		if b = e.Data; len(b) == 0 {
			return nil
		}
	}
	switch b[0] {
	case message.IDUnconnectedPing, message.IDUnconnectedPingOpenConnections:
		return h.handleUnconnectedPing(b[1:], addr)
	case message.IDOpenConnectionRequest1:
		return h.handleOpenConnectionRequest1(b[1:], addr)
	case message.IDOpenConnectionRequest2:
		return h.handleOpenConnectionRequest2(b[1:], addr)
	}
	if b[0]&bitFlagDatagram != 0 {
		// In some cases, the client will keep trying to send datagrams
		// while it has already timed out. In this case, we should not return
		// an error.
		h.log().Debug("unexpected datagram", "raddr", addr.String())
		return nil
	}
	return fmt.Errorf("unknown unconnected packet (id=%x, len=%v)", b[0], len(b))
}

// handleUnconnectedPing handles an unconnected ping packet stored in buffer b,
// coming from an address.
func (h listenerConnectionHandler) handleUnconnectedPing(b []byte, addr net.Addr) error {
	pk := &message.UnconnectedPing{}
	if err := pk.UnmarshalBinary(b); err != nil {
		return fmt.Errorf("read UNCONNECTED_PING: %w", err)
	}
	h.l.stats.pings.Add(1)
	if !h.l.pings.allow(&h.l.conf, addr, time.Now()) {
		return nil
	}
	pongData := *h.l.pongData.Load()
	if f := h.l.pongDataFunc.Load(); f != nil {
		pongData = (*f)(addr)
		if len(pongData) > math.MaxInt16 {
			return fmt.Errorf("pong data func: data must be no longer than %d bytes, got %d", math.MaxInt16, len(pongData))
		}
	}
	data, _ := (&message.UnconnectedPong{ServerGUID: h.l.id, PingTime: pk.PingTime, Data: pongData}).MarshalBinary()
	return h.l.writeOffline(data, addr)
}

// handleOpenConnectionRequest1 handles an open connection request 1 packet
// stored in buffer b, coming from an address.
func (h listenerConnectionHandler) handleOpenConnectionRequest1(b []byte, addr net.Addr) error {
	pk := &message.OpenConnectionRequest1{}
	if err := pk.UnmarshalBinary(b); err != nil {
		return fmt.Errorf("read OPEN_CONNECTION_REQUEST_1: %w", err)
	}
	h.l.stats.connectionAttempts.Add(1)
	mtuSize := min(pk.MTU, h.l.maxMTU())

	if !h.l.conf.acceptsProtocol(pk.ClientProtocol) {
		data, _ := (&message.IncompatibleProtocolVersion{ServerGUID: h.l.id, ServerProtocol: protocolVersion}).MarshalBinary()
		_ = h.l.writeOffline(data, addr)
		return fmt.Errorf("handle OPEN_CONNECTION_REQUEST_1: incompatible protocol version %v (listener protocol = %v)", pk.ClientProtocol, protocolVersion)
	}
	h.versions.put(addr, pk.ClientProtocol, time.Now())

	// The request only proved the path towards us, so pad the reply to the size
	// being granted: a peer that cannot receive it hears nothing and steps its
	// own MTU ladder down. Grants up to safeMTUSize need no proof.
	padded := mtuSize > safeMTUSize
	if padded && !h.l.mtuProbes.allow(time.Now()) {
		mtuSize, padded = safeMTUSize, false
	}

	data, _ := (&message.OpenConnectionReply1{ServerGUID: h.l.id, Cookie: h.cookie(addr, h.cookieSalt.Load()), ServerHasSecurity: !h.l.conf.DisableCookies, MTU: mtuSize, Padded: padded}).MarshalBinary()
	return h.l.writeOffline(data, addr)
}

// handleOpenConnectionRequest2 handles an open connection request 2 packet
// stored in buffer b, coming from an address.
func (h listenerConnectionHandler) handleOpenConnectionRequest2(b []byte, addr net.Addr) error {
	pk := &message.OpenConnectionRequest2{ServerHasSecurity: !h.l.conf.DisableCookies}
	if err := pk.UnmarshalBinary(b); err != nil {
		return fmt.Errorf("read OPEN_CONNECTION_REQUEST_2: %w", err)
	}
	if expected := h.cookie(addr, h.cookieSalt.Load()); pk.Cookie != expected &&
		pk.Cookie != h.cookie(addr, h.previousSalt.Load()) {
		return fmt.Errorf("handle OPEN_CONNECTION_REQUEST_2: invalid cookie '%x', expected '%x'", pk.Cookie, expected)
	}

	// Vanilla clients always provide a negative ClientGUID.
	if pk.ClientGUID >= 0 {
		return fmt.Errorf("handle OPEN_CONNECTION_REQUEST_2: invalid ClientGUID '%d', expected negative", pk.ClientGUID)
	}

	// Floor the grant: newConn treats an MTU of 0 as unset and would default a
	// nonsense request to the unproven maximum.
	mtuSize := max(min(pk.MTU, h.l.maxMTU()), minMTUSize)
	version := h.versions.take(addr, time.Now())

	if l := h.l.hooks.attempt.get(); l != nil {
		e := &AttemptEvent{Addr: addr, ClientGUID: pk.ClientGUID, RequestedMTU: pk.MTU, MTU: mtuSize, Protocol: version}
		if runVerdict(h.l.conf.ErrorLog, e, l) == Drop {
			return nil
		}
		// A hook may only lower the MTU, never raise it past what was granted.
		mtuSize = max(min(e.MTU, mtuSize), minMTUSize)
	}

	if !h.l.pending.enter(&h.l.conf, addr) {
		return nil
	}

	data, _ := (&message.OpenConnectionReply2{ServerGUID: h.l.id, ClientAddress: resolve(addr), MTU: mtuSize}).MarshalBinary()
	if err := h.l.writeOffline(data, addr); err != nil {
		h.l.pending.leave(addr)
		return fmt.Errorf("send OPEN_CONNECTION_REPLY_2: %w", err)
	}

	h.l.stats.connectionsStarted.Add(1)
	// Stored before the next packet is read, so a request sent twice cannot make
	// two connections.
	conn := newConn(h.l.conn, addr, mtuSize, h)
	conn.listener = h.l
	conn.protocol = version
	h.l.connections.Store(resolve(addr), conn)
	go func() {
		leave := sync.OnceFunc(func() { h.l.pending.leave(addr) })
		defer leave()
		t := time.NewTimer(time.Second * 10)
		defer t.Stop()
		select {
		case <-conn.connected:
			leave()
			// Add the connection to the incoming channel so that a caller of
			// Accept() can receive it. Count it first: Accept() can return as
			// soon as the send happens, and Stats() must already include it.
			h.l.stats.connectionsAccepted.Add(1)
			if l := h.l.hooks.connect.get(); l != nil {
				runConnHooks(h.l.conf.ErrorLog, conn, l)
			}
			select {
			case h.l.incoming <- conn:
			case <-h.l.closed:
				h.l.stats.connectionsAccepted.Add(^uint64(0))
				_ = conn.Close()
			}
		case <-h.l.closed:
			_ = conn.Close()
		case <-t.C:
			// It took too long to complete this connection. We close it and go
			// back to accepting.
			_ = conn.Close()
		}
	}()
	return nil
}

func (h listenerConnectionHandler) handle(conn *Conn, b []byte) (handled bool, err error) {
	switch b[0] {
	case message.IDConnectionRequest:
		return true, h.handleConnectionRequest(conn, b[1:])
	case message.IDConnectionRequestAccepted:
		return true, errUnexpectedCRA
	case message.IDNewIncomingConnection:
		h.handleNewIncomingConnection(conn)
		return true, nil
	case message.IDConnectedPing:
		return true, handleConnectedPing(conn, b[1:])
	case message.IDConnectedPong:
		return true, handleConnectedPong(b[1:])
	case message.IDDisconnectNotification:
		conn.closeImmediately()
		return true, nil
	case message.IDDetectLostConnections:
		// Let the other end know the connection is still alive.
		return true, conn.send(&message.ConnectedPing{PingTime: timestamp()})
	default:
		return false, nil
	}
}

// handleConnectionRequest handles a connection request packet inside of buffer
// b. An error is returned if the packet was invalid.
func (h listenerConnectionHandler) handleConnectionRequest(conn *Conn, b []byte) error {
	pk := &message.ConnectionRequest{}
	if err := pk.UnmarshalBinary(b); err != nil {
		return fmt.Errorf("read CONNECTION_REQUEST: %w", err)
	}
	start := time.Now().Add(-time.Millisecond * time.Duration(pk.RequestTime))
	conn.systemStart.Store(&start)
	return conn.send(&message.ConnectionRequestAccepted{
		ClientAddress:   resolve(conn.raddr),
		SystemAddresses: message.NewLocalSystemAddresses(resolve(conn.conn.LocalAddr())),
		PingTime:        pk.RequestTime,
		PongTime:        timestamp(),
	})
}

// handleNewIncomingConnection handles an incoming connection packet from the
// client, finalising the Conn.
func (h listenerConnectionHandler) handleNewIncomingConnection(conn *Conn) {
	select {
	case <-conn.connected:
	default:
		close(conn.connected)
	}
}

type dialerConnectionHandler struct{ l *slog.Logger }

func (h dialerConnectionHandler) log() *slog.Logger {
	return h.l
}

func (h dialerConnectionHandler) close(conn *Conn) {
	_ = conn.conn.Close()
}

func (h dialerConnectionHandler) handle(conn *Conn, b []byte) (handled bool, err error) {
	switch b[0] {
	case message.IDConnectionRequest:
		return true, nil
	case message.IDConnectionRequestAccepted:
		return true, h.handleConnectionRequestAccepted(conn, b[1:])
	case message.IDNewIncomingConnection:
		return true, nil
	case message.IDConnectedPing:
		return true, handleConnectedPing(conn, b[1:])
	case message.IDConnectedPong:
		return true, handleConnectedPong(b[1:])
	case message.IDDisconnectNotification:
		conn.closeImmediately()
		return true, nil
	case message.IDDetectLostConnections:
		// Let the other end know the connection is still alive.
		return true, conn.send(&message.ConnectedPing{PingTime: timestamp()})
	default:
		return false, nil
	}
}

// handleConnectionRequestAccepted handles a serialised connection request
// accepted packet in b, and returns an error if not successful.
func (h dialerConnectionHandler) handleConnectionRequestAccepted(conn *Conn, b []byte) error {
	pk := &message.ConnectionRequestAccepted{}
	if err := pk.UnmarshalBinary(b); err != nil {
		return fmt.Errorf("read CONNECTION_REQUEST_ACCEPTED: %w", err)
	}
	select {
	case <-conn.connected:
		return nil
	default:
		// Make sure to send NewIncomingConnection before closing conn.connected.
		err := conn.send(&message.NewIncomingConnection{
			ServerAddress:   resolve(conn.raddr),
			SystemAddresses: message.NewSystemAddresses(resolve(conn.conn.LocalAddr())),
			PingTime:        pk.PongTime,
			PongTime:        timestamp(),
		})
		close(conn.connected)
		return err
	}
}

// handleConnectedPing handles a connected ping packet inside of buffer b. An
// error is returned if the packet was invalid.
func handleConnectedPing(conn *Conn, b []byte) error {
	pk := &message.ConnectedPing{}
	if err := pk.UnmarshalBinary(b); err != nil {
		return fmt.Errorf("read CONNECTED_PING: %w", err)
	}
	// Respond with a connected pong that has the ping timestamp found in the
	// connected ping, and our own timestamp for the pong timestamp.
	return conn.sendUnreliable(&message.ConnectedPong{PingTime: pk.PingTime, PongTime: timestamp()})
}

// handleConnectedPong handles a connected pong packet inside of buffer b. An
// error is returned if the packet was invalid.
func handleConnectedPong(b []byte) error {
	pk := &message.ConnectedPong{}
	if err := pk.UnmarshalBinary(b); err != nil {
		return fmt.Errorf("read CONNECTED_PONG: %w", err)
	}
	if pk.PingTime > timestamp() {
		return fmt.Errorf("handle CONNECTED_PONG: timestamp is in the future")
	}
	// We don't actually use the ConnectedPong to measure rtt. It is too
	// unreliable and doesn't give a good idea of the connection quality.
	return nil
}
