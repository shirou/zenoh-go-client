package transport

import (
	"bytes"
	"errors"
	"fmt"
	"testing"

	"go.ymotongpoo.com/pbt"
)

// The property in this file runs random sequences of fragments and
// clears on a few lanes of a Reassembler and checks each result against
// the rules in the Reassembler doc comment, kept per lane as the bytes
// gathered so far and the seq_num expected next. Most fragments carry
// the expected seq_num so that messages complete; the others open a
// gap. Bodies are overwritten after each Push, as the reader reuses its
// batch buffer, and a delivered message must not change afterwards, so
// it may share memory neither with the bodies nor with the lane buffer.

var reassemblyLanes = []LaneKey{
	{Priority: 5, Reliable: true},
	{Priority: 5, Reliable: false},
	{Priority: 1, Reliable: true},
}

// laneModel is what the model knows about one lane.
type laneModel struct {
	active  bool
	next    uint64
	buf     []byte
	wrapped bool // the seq_num wrapped inside the message being gathered
}

type pushResult struct {
	out []byte
	err error
	// changed names an earlier delivered message whose bytes changed
	// during this Push.
	changed string
}

// delivered is a message Push returned, and a copy taken at the time.
type delivered struct {
	out, copy []byte
}

// push applies one fragment to a lane by the documented rules and
// returns the lane after it and what Push must return.
func (m laneModel) push(sn uint64, more bool, body []byte, maxSize int, mask uint64) (laneModel, pushResult) {
	if m.active && sn != m.next {
		return laneModel{}, pushResult{err: ErrReassemblySNGap}
	}
	if !m.active {
		m = laneModel{active: true}
	}
	if len(m.buf)+len(body) > maxSize {
		return laneModel{}, pushResult{err: ErrReassemblyTooLarge}
	}
	// A copy, as m shares its buffer with the lane in the model and
	// push runs on that lane twice per command, from Post and Next.
	m.buf = append(bytes.Clone(m.buf), body...)
	m.next = (sn + 1) & mask
	m.wrapped = m.wrapped || m.next == 0
	if more {
		return m, pushResult{}
	}
	return laneModel{}, pushResult{out: m.buf}
}

func TestReassemblerFollowsModel(t *testing.T) {
	pbt.Check(t, func(t *pbt.T) {
		var (
			lanes   map[LaneKey]laneModel
			r       *Reassembler
			maxSize int
			mask    uint64
			// Messages delivered so far, checked after every Push.
			outs []delivered
			// Seen while the program runs, for the coverage checks.
			multi, wrapped, gap, tooLarge, clearActive, interleaved bool
		)

		genSN := pbt.Frequency(
			pbt.W(1, pbt.Map(pbt.Uint64(), func(n uint64) uint64 { return n & mask })),
			pbt.W(1, pbt.Map(pbt.IntRange(0, 2), func(d int) uint64 { return mask - uint64(d) })),
		)
		// push is drawn against the model as it stands, so that most
		// fragments carry the seq_num their lane expects.
		push := pbt.Bind(pbt.SampledFrom(reassemblyLanes), func(lane LaneKey) pbt.Gen[pbt.Command] {
			m := lanes[lane]
			sn := genSN
			if m.active {
				sn = pbt.Frequency(
					pbt.W(8, pbt.Just(m.next)),
					pbt.W(1, pbt.Just((m.next+1)&mask)),
					pbt.W(1, genSN),
				)
			}
			return pbt.Custom("fragment", func(t *pbt.T) pbt.Command {
				sn := sn.Draw(t, "sn")
				more := pbt.IntRange(0, 2).Draw(t, "more") > 0
				// Never empty, as the Fragmenter writes them: an
				// empty body could make a message of no bytes.
				body := pbt.BytesN(1, 12).Draw(t, "body")
				return pbt.Command{Name: "push", Args: []any{lane, sn, more, body},
					Run: func(pbt.Env) any {
						in := bytes.Clone(body)
						out, err := r.Push(lane, sn, more, in)
						for i := range in {
							in[i] ^= 0xFF
						}
						res := pushResult{out: bytes.Clone(out), err: err}
						for i, d := range outs {
							if !bytes.Equal(d.out, d.copy) {
								res.changed = fmt.Sprintf("delivered message %d is now %x, was %x", i, d.out, d.copy)
							}
						}
						if out != nil {
							outs = append(outs, delivered{out, bytes.Clone(out)})
						}
						return res
					},
					Next: func(pbt.Var) {
						lanes[lane], _ = lanes[lane].push(sn, more, body, maxSize, mask)
					},
					Post: func(_ pbt.Env, res any) error {
						m := lanes[lane]
						_, want := m.push(sn, more, body, maxSize, mask)
						got := res.(pushResult)
						// Push returns nil until a message completes.
						if !errors.Is(got.err, want.err) || !bytes.Equal(got.out, want.out) || (got.out == nil) != (want.out == nil) {
							return fmt.Errorf("Push = (%x, %v), want (%x, %v)", got.out, got.err, want.out, want.err)
						}
						if got.changed != "" {
							return errors.New(got.changed)
						}
						switch {
						case want.out != nil:
							multi = multi || m.active
							wrapped = wrapped || m.wrapped
							for l, o := range lanes {
								interleaved = interleaved || (l != lane && o.active)
							}
						case errors.Is(want.err, ErrReassemblySNGap):
							gap = true
						case errors.Is(want.err, ErrReassemblyTooLarge):
							tooLarge = true
						}
						return nil
					}}
			})
		})
		clearLane := pbt.Map(pbt.SampledFrom(reassemblyLanes), func(lane LaneKey) pbt.Command {
			return pbt.Command{Name: "clear", Args: []any{lane},
				Run:  func(pbt.Env) any { r.Clear(lane); return nil },
				Next: func(pbt.Var) { lanes[lane] = laneModel{} },
				Post: func(pbt.Env, any) error {
					clearActive = clearActive || lanes[lane].active
					return nil
				}}
		})

		maxSize = pbt.IntRange(1, 40).Draw(t, "max message size")
		// The masks a negotiated resolution gives (7, 14, 28 and 63 bits)
		// and 0 for none.
		snMask := pbt.SampledFrom([]uint64{1<<7 - 1, 1<<14 - 1, 1<<28 - 1, 1<<63 - 1, 0}).Draw(t, "sn mask")
		mask = effectiveMask(snMask)
		prog := pbt.Commands(func() {
			lanes = map[LaneKey]laneModel{}
		}, func() pbt.CommandGen {
			return pbt.Frequency(pbt.W(12, push), pbt.W(1, clearLane))
		}).Draw(t, "cmds")

		r = NewReassembler(maxSize, snMask)
		outs = nil
		prog.RunSequential(t)
		t.Cover(multi, 15, "a message of several fragments")
		t.Cover(wrapped, 5, "seq_num wraps inside a message")
		t.Cover(interleaved, 20, "a message completes while another lane gathers")
		t.Cover(gap, 20, "a gap")
		t.Cover(tooLarge, 20, "a message too large")
		t.Cover(clearActive, 5, "a clear drops a partial message")
	}, pbt.CheckCoverage())
}
