package engine

import (
	"context"
	"sync"
	"time"

	"github.com/Olyssara/IcoriaDB/internal/env"
)

// flushWorker memiliki satu pekerjaan agar antrean memtable immutable
// dibatasi: satu pekerjaan berjalan + satu entri menunggu publikasi.
type flushWorker struct {
	mu     sync.Mutex
	active bool
	done   chan struct{}
	err    error
	env    env.Env
}

func newFlushWorker(e env.Env) *flushWorker { return &flushWorker{env: e} }

func (w *flushWorker) start(fn func() error) error {
	w.mu.Lock()
	if w.active {
		w.mu.Unlock()
		return nil
	}
	w.active = true
	w.done = make(chan struct{})
	w.err = nil
	done := w.done
	w.mu.Unlock()
	w.env.Go(func() {
		err := fn()
		w.mu.Lock()
		w.err = err
		w.active = false
		close(done)
		w.mu.Unlock()
	})
	return nil
}

func (w *flushWorker) isRunning() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.active
}

func (w *flushWorker) resultError() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.active || w.done == nil {
		return nil
	}
	return w.err
}

func (w *flushWorker) pending() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.done != nil
}

func (w *flushWorker) wait() error {
	w.mu.Lock()
	done := w.done
	running := w.active
	w.mu.Unlock()
	if running && done != nil {
		<-done
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.err
}

// waitTimeout seperti wait, tetapi berhenti menunggu setelah timeout.
// timedOut=false saat pekerjaan selesai (termasuk bersamaan dengan timer)
// agar commit yang sudah aman dipublikasikan tidak dilaporkan timeout.
func (w *flushWorker) waitTimeout(timeout time.Duration) (timedOut bool, err error) {
	w.mu.Lock()
	done := w.done
	running := w.active
	w.mu.Unlock()
	if running && done != nil {
		select {
		case <-done:
		default:
			select {
			case <-done:
			case <-w.env.Clock().After(timeout):
				select {
				case <-done:
				default:
					return true, nil
				}
			}
		}
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	return false, w.err
}

func (w *flushWorker) takeResult() (bool, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.active {
		return false, nil
	}
	if w.done == nil {
		return false, nil
	}
	select {
	case <-w.done:
		err := w.err
		w.done = nil
		w.err = nil
		return true, err
	default:
		return false, nil
	}
}

// waitContext menunggu pekerjaan selesai, timeout opsional, atau context
// dibatalkan. Hasil kerja tetap diambil pemanggil lewat takeResult agar
// pembatalan tidak menghilangkan error flush yang sebenarnya.
func (w *flushWorker) waitContext(ctx context.Context, timeout time.Duration) (timedOut, canceled bool, err error) {
	if ctx == nil {
		ctx = context.Background()
	}
	w.mu.Lock()
	done := w.done
	running := w.active
	w.mu.Unlock()
	if running && done != nil {
		var timer <-chan time.Time
		if timeout > 0 {
			timer = w.env.Clock().After(timeout)
		}
		select {
		case <-done:
		case <-timer:
			select {
			case <-done:
			default:
				return true, false, nil
			}
		case <-ctx.Done():
			select {
			case <-done:
			default:
				return false, true, ctx.Err()
			}
		}
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	return false, false, w.err
}
