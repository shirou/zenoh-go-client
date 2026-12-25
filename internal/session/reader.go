package session

import (
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"runtime/debug"
	"sync/atomic"
	"time"

	"github.com/shirou/zenoh-go-client/internal/codec"
	"github.com/shirou/zenoh-go-client/internal/limits"
	"github.com/shirou/zenoh-go-client/internal/link"
	"github.com/shirou/zenoh-go-client/internal/transport"
	"github.com/shirou/zenoh-go-client/internal/wire"
)

// ReaderConfig bundles the stateful dependencies a reader loop needs.
type ReaderConfig struct {
	Link        link.Link
	Reassembler *transport.Reassembler
	// Order is set for a datagram link. Batches on it may be missing or out
	// of order, and a malformed one is dropped instead of ending the link.
	Order          *transport.LaneOrder
	Dispatch       transport.InboundDispatch
	Logger         *slog.Logger
	Stats          *transport.TrafficStats // counts received network messages; may be nil
	LastRecvUnixMs *atomic.Int64           // set on every inbound batch for lease watchdog
	// OnClose is invoked if the peer sends a CLOSE. Receives the reason code.
	OnClose func(reason uint8)
}

// readerLoop reads batches from the link, decodes transport messages, and
// extracts network messages from FRAME / FRAGMENT bodies. Each completed
// network message is passed to Dispatch.
//
// Exits on: io.EOF (clean peer close), read error (triggers reconnect via
// link-level failure), or CLOSE from peer (triggers OnClose + clean exit).
func readerLoop(cfg ReaderConfig, closing <-chan struct{}) {
	defer func() {
		if r := recover(); r != nil {
			cfg.Logger.Error("reader panicked",
				"panic", r,
				"stack", string(debug.Stack()))
		}
	}()

	buf := make([]byte, limits.BatchSize)
	for {
		select {
		case <-closing:
			return
		default:
		}

		n, err := cfg.Link.ReadBatch(buf)
		if cfg.Order != nil && errors.Is(err, transport.ErrBadCompressedBatch) {
			cfg.LastRecvUnixMs.Store(time.Now().UnixMilli())
			cfg.Logger.Debug("reader: datagram dropped", "err", err)
			continue
		}
		if err != nil {
			// If shutdown was already initiated, the link was closed under
			// us on purpose — don't WARN.
			shuttingDown := false
			select {
			case <-closing:
				shuttingDown = true
			default:
			}
			switch {
			case errors.Is(err, io.EOF):
				cfg.Logger.Debug("reader: peer closed link (EOF)")
			case shuttingDown || errors.Is(err, net.ErrClosed):
				cfg.Logger.Debug("reader: link closed during shutdown", "err", err)
			default:
				cfg.Logger.Warn("reader: link read failed", "err", err)
			}
			return
		}
		cfg.LastRecvUnixMs.Store(time.Now().UnixMilli())

		if err := processBatch(cfg, buf[:n]); err != nil {
			// The state of a peer that exceeds a limit is not consistent
			// any more, whatever the link.
			overLimit := errors.Is(err, errTooManyInterests) || errors.Is(err, errTooManyAggregates)
			if cfg.Order != nil && !overLimit {
				cfg.Logger.Debug("reader: datagram dropped", "err", err)
				continue
			}
			cfg.Logger.Warn("reader: closing the link after a bad batch", "err", err)
			// Malformed batch → close the link; the session-level
			// reconnect manager will re-establish.
			return
		}
	}
}

// processBatch decodes one batch: iterate transport messages, handle
// FRAME/FRAGMENT bodies and signalling messages.
func processBatch(cfg ReaderConfig, batch []byte) error {
	r := codec.NewReader(batch)
	for r.Len() > 0 {
		h, err := r.DecodeHeader()
		if err != nil {
			return fmt.Errorf("header: %w", err)
		}
		switch h.ID {
		case wire.IDTransportKeepAlive:
			if _, err := wire.DecodeKeepAlive(r, h); err != nil {
				return err
			}
		case wire.IDTransportClose:
			cl, err := wire.DecodeClose(r, h)
			if err != nil {
				return err
			}
			if cfg.OnClose != nil {
				cfg.OnClose(cl.Reason)
			}
			return nil
		case wire.IDTransportFrame:
			frame, err := wire.DecodeFrame(r, h)
			if err != nil {
				return fmt.Errorf("FRAME: %w", err)
			}
			prio := transport.LanePriorityFromExts(frame.Extensions)
			if cfg.Order != nil {
				lane := transport.LaneKey{Priority: prio, Reliable: frame.Reliable}
				if fresh, _ := cfg.Order.Advance(lane, frame.SeqNum); !fresh {
					// The rest of the batch goes with it. zenoh-rust
					// can put frames of another lane there, but on
					// such a link anything may be lost.
					return nil
				}
				cfg.Reassembler.EndSkip(lane)
			}
			if err := transport.DispatchFrameMessages(r, prio, cfg.Dispatch, cfg.Stats); err != nil {
				return err
			}
			// Keep iterating: the frame body ended at the first
			// transport-range header byte. The peer opens a new FRAME
			// mid-batch when reliability or priority changes, and may
			// append KEEPALIVE / CLOSE after it.
		case wire.IDTransportFragment:
			frag, err := wire.DecodeFragment(r, h)
			if err != nil {
				return fmt.Errorf("FRAGMENT: %w", err)
			}
			lane := transport.LaneKey{
				Priority: transport.LanePriorityFromExts(frag.Extensions),
				Reliable: frag.Reliable,
			}
			if cfg.Order != nil {
				fresh, gap := cfg.Order.Advance(lane, frag.SeqNum)
				if !fresh {
					return nil
				}
				if gap {
					cfg.Reassembler.Skip(lane)
				}
			}
			// complete stays valid during the dispatch below, which is all
			// that a FRAME body in the read buffer gets, too.
			complete, err := cfg.Reassembler.Push(lane, frag.SeqNum, frag.More, frag.Body)
			if err != nil {
				cfg.Logger.Warn("reader: fragment reassembly reset", "err", err, "lane", lane)
				// Non-fatal: keep reading.
				if frag.More && (cfg.Order != nil || errors.Is(err, transport.ErrReassemblyTooLarge)) {
					// The rest is no message of its own.
					cfg.Reassembler.Skip(lane)
				}
				return nil
			}
			if complete != nil {
				if err := transport.DispatchReassembled(complete, lane.Priority, cfg.Dispatch, cfg.Stats); err != nil {
					return err
				}
			}
			// FRAGMENT's body extends to the end of the batch, so the
			// loop terminates on the next iteration.
		case wire.IDTransportOAM:
			// Transport OAM not yet decoded. Without a length we can't
			// reliably find the next message in the batch, so treat as a
			// protocol violation and close the link.
			return fmt.Errorf("transport OAM not supported (id=%#x)", h.ID)
		default:
			return fmt.Errorf("unexpected transport msg id=%#x inside active session", h.ID)
		}
	}
	return nil
}
