package ownership_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/apsis-io/velocity/ownership"
	"github.com/apsis-io/velocity/traits"
)

func knownSpanModelError(err error) bool {
	return errors.Is(err, ownership.ErrConflict) ||
		errors.Is(err, ownership.ErrMoved) ||
		errors.Is(err, ownership.ErrReleased) ||
		errors.Is(err, ownership.ErrSealed) ||
		errors.Is(err, ownership.ErrDuplicateCell) ||
		errors.Is(err, ownership.ErrSpanDetach) ||
		errors.Is(err, context.Canceled) ||
		errors.Is(err, context.DeadlineExceeded)
}

func FuzzSpanModel(f *testing.F) {
	f.Add([]byte{0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15})
	f.Add([]byte{4, 6, 9, 2, 11, 13, 14, 15, 3, 7, 1, 8})
	f.Add([]byte{5, 5, 6, 7, 8, 9, 12, 10, 11, 14, 15})

	f.Fuzz(func(t *testing.T, ops []byte) {
		const nCells = 4

		cells := make([]*ownership.Owner[int], nCells)
		for i := range cells {
			cells[i] = ownership.Own(i)
		}

		type pendingAsync struct {
			fut    *traits.Future[int]
			cancel context.CancelFunc
		}

		var (
			reads  []*ownership.ReadBorrow[int]
			writes []*ownership.WriteBorrow[int]
			ownedM []*ownership.Owner[[]*int]
			ownedV []*ownership.Owner[[]int]
			asyncs []pendingAsync
		)

		pickPair := func(b byte) []*ownership.Owner[int] {
			a := int(b % nCells)

			c := int((b/nCells + 1) % nCells)
			if a == c {
				c = (c + 1) % nCells
			}

			return []*ownership.Owner[int]{cells[a], cells[c]}
		}

		for i, op := range ops {
			if i >= 64 {
				break
			}

			idx := int(op % nCells)

			switch op % 16 {
			case 0: // Borrow
				if rb, err := cells[idx].Borrow(); err == nil {
					reads = append(reads, rb)
				} else if !knownSpanModelError(err) {
					t.Fatalf("Borrow: %v", err)
				}

			case 1: // BorrowMut
				if wb, err := cells[idx].BorrowMut(); err == nil {
					writes = append(writes, wb)
				} else if !knownSpanModelError(err) {
					t.Fatalf("BorrowMut: %v", err)
				}

			case 2: // Release a read borrow
				if len(reads) > 0 {
					_ = reads[len(reads)-1].Release()
					reads = reads[:len(reads)-1]
				}

			case 3: // Release a write borrow
				if len(writes) > 0 {
					_ = writes[len(writes)-1].Release()
					writes = writes[:len(writes)-1]
				}

			case 4: // MarkReady bit 0 or 1
				bit := uint64(1 << (op & 1))
				if err := cells[idx].MarkReady(bit); err != nil && !knownSpanModelError(err) {
					t.Fatalf("MarkReady: %v", err)
				}

			case 5: // Async eager SpanMut (possibly with WithNeed/WithMark)
				ctx, cancel := context.WithCancel(context.Background())

				var opts []ownership.SpanOption
				if op&16 != 0 {
					opts = append(opts, ownership.WithNeed(1))
				}

				if op&32 != 0 {
					opts = append(opts, ownership.WithMark(2))
				}

				fut := ownership.SpanMutAsync(ctx, pickPair(op>>2), func(ptrs []*int) (int, error) {
					*ptrs[0]++
					*ptrs[1]++

					return *ptrs[0] + *ptrs[1], nil
				}, opts...)
				asyncs = append(asyncs, pendingAsync{fut: fut, cancel: cancel})

			case 6: // Async backfill SpanMut
				ctx, cancel := context.WithCancel(context.Background())

				var opts []ownership.SpanOption

				opts = append(opts, ownership.WithBackfill(2))
				if op&16 != 0 {
					opts = append(opts, ownership.WithNeed(1))
				}

				fut := ownership.SpanMutAsync(ctx, pickPair(op>>2), func(ptrs []*int) (int, error) {
					*ptrs[0]++
					return *ptrs[0], nil
				}, opts...)
				asyncs = append(asyncs, pendingAsync{fut: fut, cancel: cancel})

			case 7: // Async SpanView (eager or backfill)
				ctx, cancel := context.WithCancel(context.Background())

				var opts []ownership.SpanOption
				if op&16 != 0 {
					opts = append(opts, ownership.WithBackfill(1))
				}

				if op&32 != 0 {
					opts = append(opts, ownership.WithNeed(1))
				}

				fut := ownership.SpanViewAsync(ctx, pickPair(op>>2), func(vals []int) (int, error) {
					return vals[0] + vals[1], nil
				}, opts...)
				asyncs = append(asyncs, pendingAsync{fut: fut, cancel: cancel})

			case 8: // Cancel oldest pending async
				if len(asyncs) > 0 {
					p := asyncs[0]
					asyncs = asyncs[1:]

					p.cancel()

					awaitCtx, c := context.WithTimeout(context.Background(), 2*time.Second)
					if _, err := p.fut.Await(awaitCtx); err != nil && !knownSpanModelError(err) {
						c()
						t.Fatalf("cancelled async: %v", err)
					}

					c()
				}

			case 9: // Sync SpanMut with short timeout (eager or backfill)
				ctx, cancel := context.WithTimeout(context.Background(), time.Millisecond)

				var opts []ownership.SpanOption
				if op&16 != 0 {
					opts = append(opts, ownership.WithBackfill(1))
				}

				if _, err := ownership.SpanMut(ctx, pickPair(op>>2), func(ptrs []*int) (int, error) {
					*ptrs[0]++
					return *ptrs[0], nil
				}, opts...); err != nil && !knownSpanModelError(err) {
					cancel()
					t.Fatalf("sync SpanMut: %v", err)
				}

				cancel()

			case 10: // OwnSpanMut with short timeout + verify Detach refused
				ctx, cancel := context.WithTimeout(context.Background(), time.Millisecond)
				if o, err := ownership.OwnSpanMut(ctx, pickPair(op>>2), ownership.WithMark(2)); err == nil {
					if _, derr := o.Detach(); !errors.Is(derr, ownership.ErrSpanDetach) {
						cancel()
						t.Fatalf("OwnSpanMut.Detach = %v, want ErrSpanDetach", derr)
					}

					ownedM = append(ownedM, o)
				} else if !knownSpanModelError(err) {
					cancel()
					t.Fatalf("OwnSpanMut: %v", err)
				}

				cancel()

			case 11: // OwnSpanView with short timeout
				ctx, cancel := context.WithTimeout(context.Background(), time.Millisecond)
				if o, err := ownership.OwnSpanView(ctx, pickPair(op>>2)); err == nil {
					ownedV = append(ownedV, o)
				} else if !knownSpanModelError(err) {
					cancel()
					t.Fatalf("OwnSpanView: %v", err)
				}

				cancel()

			case 12: // Release an OwnSpanMut (optionally Move first)
				if len(ownedM) > 0 {
					o := ownedM[len(ownedM)-1]
					ownedM = ownedM[:len(ownedM)-1]

					if op&16 != 0 {
						if moved, err := o.Move(); err == nil {
							o = moved
						}
					}

					if err := o.Release(); err != nil && !knownSpanModelError(err) {
						t.Fatalf("ownedM.Release: %v", err)
					}
				}

			case 13: // Release an OwnSpanView
				if len(ownedV) > 0 {
					o := ownedV[len(ownedV)-1]
					ownedV = ownedV[:len(ownedV)-1]

					if err := o.Release(); err != nil && !knownSpanModelError(err) {
						t.Fatalf("ownedV.Release: %v", err)
					}
				}

			case 14: // Seal a cell
				if err := cells[idx].Seal(); err != nil && !knownSpanModelError(err) {
					t.Fatalf("Seal: %v", err)
				}

			case 15: // Release a cell
				if err := cells[idx].Release(); err != nil && !knownSpanModelError(err) {
					t.Fatalf("Release: %v", err)
				}
			}
		}

		// Clean teardown: cancel all remaining asyncs, release all borrows and
		// owned spans, then assert every cell reaches a completely clean state
		// with zero leaked borrows, zero stranded pending counts, and zero
		// lingering ready waiters.
		for _, p := range asyncs {
			p.cancel()
		}

		for _, rb := range reads {
			_ = rb.Release()
		}

		for _, wb := range writes {
			_ = wb.Release()
		}

		for _, o := range ownedM {
			_ = o.Release()
		}

		for _, o := range ownedV {
			_ = o.Release()
		}

		awaitCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()

		for _, p := range asyncs {
			if _, err := p.fut.Await(awaitCtx); err != nil && !knownSpanModelError(err) {
				t.Fatalf("teardown async: %v", err)
			}
		}

		for i, c := range cells {
			st := c.State()
			if st.Readers != 0 || st.Writer || st.Pending != 0 || st.ReadyWaiters != 0 {
				t.Fatalf("cell %d leaked state after teardown: %+v", i, st)
			}

			if st.Sealed {
				select {
				case <-c.Drained():
				case <-time.After(time.Second):
					t.Fatalf("sealed cell %d Drained() did not close", i)
				}
			}

			if err := c.Release(); err != nil {
				t.Fatalf("final cell %d Release: %v", i, err)
			}
		}
	})
}
