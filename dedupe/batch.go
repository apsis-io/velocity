package dedupe

import (
	"context"

	"github.com/apsis-io/velocity/traits"
)

// DoBatch executes one function for all requested keys and aligns the result map
// with the requested keys. It is a plain-value form like Do, and an owned group
// reports ErrOwnedResult for every key.
func (g *Group[K, V]) DoBatch(ctx context.Context, keys []K, fn func(context.Context, []K) (map[K]V, error)) map[K]traits.Result[V] {
	g.ready()

	results := make(map[K]traits.Result[V], len(keys))

	var err error

	switch {
	case g.owned:
		err = ErrOwnedResult
	case ctx == nil:
		err = ErrNilContext
	case fn == nil:
		err = ErrNilFunction
	case ctx.Err() != nil:
		// Refused at the door like Do and DoShared: joining with a dead
		// context registers leaders whose goroutine then races the rollback,
		// and a key caught mid-rollback used to wedge in the backend forever.
		err = context.Cause(ctx)
	}

	if err != nil {
		for _, key := range keys {
			results[key] = traits.Result[V]{Err: err}
		}

		return results
	}

	unique := make([]K, 0, len(keys))

	seen := make(map[K]struct{}, len(keys))
	for _, key := range keys {
		if _, ok := seen[key]; !ok {
			seen[key] = struct{}{}
			unique = append(unique, key)
		}
	}

	leaders := make([]K, 0, len(unique))
	calls := make(map[K]*call[V], len(unique))
	leaderFor := make(map[K]bool, len(unique))

	exec := newExecution(g.baseCtx)
	for i, key := range unique {
		call, leader, err := g.joinWithExecution(ctx, key, exec)
		if err != nil {
			// Waiting for an abandoned round was cut short: undo the joins
			// made so far and report the cause for every key. The undo is
			// split by who owns the round. A key joined as a follower has a
			// running goroutine behind it, so leave is the whole story. A
			// key joined as a leader has no goroutine yet — runBatch starts
			// only after the loop — so leaving it would strand the key in
			// the backend with an open done channel forever. Solo leader
			// rounds are failed in place; leader rounds a caller slipped on
			// during the join loop are handed to that caller on a goroutine,
			// so they get the real work rather than this failure.
			var orphaned []K

			for _, joined := range unique[:i] {
				if !leaderFor[joined] {
					g.leave(joined, calls[joined])

					continue
				}

				if g.failRoundIfSolo(joined, calls[joined], err) {
					continue
				}

				orphaned = append(orphaned, joined)
				g.leave(joined, calls[joined])
			}

			if len(orphaned) > 0 {
				go g.runBatch(orphaned, calls, fn)
			} else {
				exec.cancel()
			}

			for _, key := range keys {
				results[key] = traits.Result[V]{Err: err}
			}

			return results
		}

		calls[key] = call
		leaderFor[key] = leader

		if leader {
			leaders = append(leaders, key)
		}
	}

	if len(leaders) == 0 {
		exec.cancel()
	}

	if len(leaders) > 0 {
		go g.runBatch(leaders, calls, fn)
	}

	// A panic out of wait for one key must not strand the rounds of the keys
	// after it: their seats would never be left, an abandoned round behind
	// one of them would never be canceled, and an owned cell behind one would
	// never release. The defer walks whatever tail the loop did not reach.
	waited := 0

	defer func() {
		for _, key := range unique[waited:] {
			g.leave(key, calls[key])
		}
	}()

	for _, key := range unique {
		value, err := g.wait(ctx, key, calls[key])
		waited++
		results[key] = traits.Result[V]{Value: value, Err: err}
	}

	return results
}
