package pulse

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"log"
	"maps"
	"sync"
	"time"
)

type Checker func(context.Context, string, time.Duration) Result

type Scheduler struct {
	store                   *Store
	checker                 Checker
	ctx                     context.Context
	cancel                  context.CancelFunc
	concurrency             int
	mu                      sync.Mutex
	running                 map[int64]RunningSnapshot
	started, stopping       bool
	wg                      sync.WaitGroup
	stopOnce                sync.Once
	pollInterval            time.Duration
	wake                    chan struct{}
	retryAt                 map[int64]time.Time
	readRetryAt             time.Time
	ready                   chan struct{}
	createdAt               time.Time
	instanceID              string
	lastScanAt, lastWriteAt int64
	successfulWrites        uint64
	readFailures            int
	writeFailures           map[int64]int
	enabledIDs              map[int64]bool
	emitDesktopAlert        func(desktopAlert) // set before Start or Trigger
}

func NewScheduler(store *Store, concurrency int, checker Checker) (*Scheduler, error) {
	if concurrency < 1 || concurrency > 32 {
		return nil, fmt.Errorf("并发数范围为1–32")
	}
	initCtx, initCancel := context.WithTimeout(context.Background(), storeOperationTimeout)
	err := store.interruptAlertEvents(initCtx)
	initCancel()
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(context.Background())
	return &Scheduler{
		store: store, checker: checker, ctx: ctx, cancel: cancel,
		createdAt: time.Now(), instanceID: fmt.Sprintf("%x", rand.Text()),
		concurrency: concurrency, running: map[int64]RunningSnapshot{},
		writeFailures: map[int64]int{}, enabledIDs: map[int64]bool{}, retryAt: map[int64]time.Time{},
		pollInterval: 250 * time.Millisecond, wake: make(chan struct{}, 1), ready: make(chan struct{}),
	}, nil
}
func (s *Scheduler) Notify() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}
func (s *Scheduler) Start() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.started || s.stopping {
		return
	}
	s.started = true
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		var ticks <-chan time.Time
		if s.pollInterval > 0 {
			ticker := time.NewTicker(s.pollInterval)
			defer ticker.Stop()
			ticks = ticker.C
		}
		first := true
		for {
			s.scheduleDue()
			if first {
				close(s.ready)
				first = false
			}
			select {
			case <-s.ctx.Done():
				return
			case <-ticks:
			case <-s.wake:
			}
		}
	}()
}
func (s *Scheduler) scheduleDue() {
	s.mu.Lock()
	for id, at := range s.retryAt {
		if !time.Now().Before(at) {
			delete(s.retryAt, id)
		}
	}
	retry := s.readRetryAt
	stopped := s.stopping
	s.mu.Unlock()
	if stopped || time.Now().Before(retry) {
		return
	}
	ctx, cancel := context.WithTimeout(s.ctx, storeOperationTimeout)
	defer cancel()
	targets, err := s.store.targets(ctx, "ORDER BY next_check_at,id")
	if err != nil {
		if s.ctx.Err() == nil {
			log.Printf("读取到期目标失败（%T）", err)
			s.mu.Lock()
			s.readRetryAt = time.Now().Add(time.Second)
			s.readFailures++
			s.mu.Unlock()
		}
		return
	}
	s.mu.Lock()
	live := map[int64]bool{}
	s.enabledIDs = map[int64]bool{}
	for _, t := range targets {
		live[t.ID] = true
		if t.Enabled {
			s.enabledIDs[t.ID] = true
		}
	}
	for id := range s.writeFailures {
		if !live[id] {
			delete(s.writeFailures, id)
		}
	}
	s.mu.Unlock()
	for _, target := range targets {
		if !target.Enabled || target.NextCheckAt > time.Now().UnixMilli() {
			continue
		}
		// 再读配置，避免在查到到期目标后，用户恰好暂停或修改它。
		current, err := s.store.GetTarget(ctx, target.ID)
		if err != nil {
			if !errors.Is(err, ErrNotFound) && s.ctx.Err() == nil {
				s.mu.Lock()
				s.readRetryAt = time.Now().Add(time.Second)
				s.readFailures++
				s.mu.Unlock()
				return
			}
			continue
		}
		if !current.Enabled || current.NextCheckAt > time.Now().UnixMilli() {
			continue
		}
		s.launch(current)
	}
	s.mu.Lock()
	s.lastScanAt = time.Now().UnixMilli()
	s.readFailures = 0
	s.mu.Unlock()
}
func (s *Scheduler) Trigger(id int64) error {
	s.mu.Lock()
	stopping := s.stopping
	s.mu.Unlock()
	if stopping {
		return ErrStopped
	}
	ctx, cancel := context.WithTimeout(s.ctx, storeOperationTimeout)
	defer cancel()
	target, err := s.store.GetTarget(ctx, id)
	if err != nil {
		return err
	}
	return s.launch(target)
}
func (s *Scheduler) launch(target Target) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stopping {
		return ErrStopped
	}
	// Admission and removal both hold mu. Each running target occupies one slot.
	if _, busy := s.running[target.ID]; busy || len(s.running) >= s.concurrency || time.Now().Before(s.retryAt[target.ID]) {
		return ErrBusy
	}
	start := time.Now().UnixMilli()
	s.running[target.ID] = RunningSnapshot{
		StartedAt: start,
		Deadline:  start + int64(target.TimeoutSeconds)*1000 + freshnessGrace.Milliseconds(),
	}
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		defer func() {
			s.mu.Lock()
			delete(s.running, target.ID)
			s.mu.Unlock()
			s.Notify()
		}()
		checkedAt := time.Now()
		var result Result
		if s.checker != nil {
			result = s.checker(s.ctx, target.URL, time.Duration(target.TimeoutSeconds)*time.Second)
		} else {
			rules, err := parseRules(target.Rules)
			if err != nil {
				result = Result{URL: target.URL, Kind: "invalid_input", Detail: "目标规则无效"}
			} else {
				result = CheckWithRules(s.ctx, target.URL, time.Duration(target.TimeoutSeconds)*time.Second, rules)
			}
		}
		completedAt := time.Now()
		// Stop and the transition to saving use the same lock. Stop cancels
		// unfinished checks, then waits for saves that already crossed this point.
		s.mu.Lock()
		stopping := s.stopping
		s.mu.Unlock()
		if stopping {
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), storeOperationTimeout)
		defer cancel()
		event, err := s.store.recordCheckWithEvents(ctx, target, result, checkedAt, completedAt, s.instanceID, s.emitDesktopAlert != nil)
		if err != nil && !errors.Is(err, ErrNotFound) && s.ctx.Err() == nil {
			log.Printf("保存目标 %d 结果失败（%T）", target.ID, err)
			s.mu.Lock()
			s.retryAt[target.ID] = time.Now().Add(time.Second)
			s.writeFailures[target.ID]++
			s.mu.Unlock()
		} else {
			s.mu.Lock()
			delete(s.retryAt, target.ID)
			delete(s.writeFailures, target.ID)
			if err == nil {
				s.successfulWrites++
				s.lastWriteAt = time.Now().UnixMilli()
			}
			s.mu.Unlock()
			if event != nil && s.emitDesktopAlert != nil {
				s.emitDesktopAlert(desktopAlert{
					eventID:   event.ID,
					targetID:  event.TargetID,
					version:   event.ConfigVersion,
					name:      event.TargetName,
					recovered: event.Kind == "recovery",
				})
			}
		}
	}()
	return nil
}
func (s *Scheduler) RunningCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.running)
}

func (s *Scheduler) Stop() {
	s.stopOnce.Do(func() {
		s.mu.Lock()
		s.stopping = true
		s.cancel()
		s.mu.Unlock()
		s.wg.Wait()
		ctx, cancel := context.WithTimeout(context.Background(), storeOperationTimeout)
		defer cancel()
		if err := s.store.stopIncidents(ctx, s.instanceID); err != nil {
			log.Printf("保存监测停止状态失败（%T）", err)
		}
	})
}

type RunningSnapshot struct{ StartedAt, Deadline int64 }

func (s *Scheduler) RunningTimes() map[int64]RunningSnapshot {
	s.mu.Lock()
	defer s.mu.Unlock()
	return maps.Clone(s.running)
}
