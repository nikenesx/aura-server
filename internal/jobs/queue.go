package jobs

import (
	"context"
	"slices"
	"sync"

	"github.com/nikenesx/aura-server/internal/store"
)

// queue hands one stage's appointments to its loops: never the same one to two
// of them, and the doctors in turn, so one who sends five recordings at once
// does not keep the others waiting behind all five.
type queue struct {
	db       Appointments
	statuses []store.Status

	mu sync.Mutex
	// busy are the appointments being worked on now.
	busy []string
	// served are the doctors in the order they last got their turn. A restart
	// forgets it, which only starts the round anew.
	served []string
}

// take picks the next appointment; give it back with done.
func (q *queue) take(ctx context.Context) (store.Appointment, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	a, err := q.db.NextInTurn(ctx, q.busy, q.served, q.statuses...)
	if err != nil {
		return a, err
	}
	q.busy = append(q.busy, a.ID)
	q.served = append(slices.DeleteFunc(q.served, func(id string) bool { return id == a.UserID }), a.UserID)
	return a, nil
}

func (q *queue) done(id string) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.busy = slices.DeleteFunc(q.busy, func(b string) bool { return b == id })
}
