package wrappers

import (
	"context"
	"fmt"
	"sync"
	"time"
)

type Pool struct {
	specs      []LaneSpec
	lanes      []*Supervisor
	routerPort int
	logSink    func(string)
}

func NewPool(specs []LaneSpec, binary, host string, logSink func(string), routerPort int, configure func(*SupervisorOptions)) *Pool {
	pool := &Pool{specs: append([]LaneSpec(nil), specs...), routerPort: routerPort, logSink: logSink}
	prefix := len(specs) > 1
	for _, spec := range specs {
		spec := spec
		sink := logSink
		if prefix {
			sink = func(line string) { logSink(fmt.Sprintf("[%s] %s", spec.ID(), line)) }
		}
		options := SupervisorOptions{
			Binary: binary, BaseDir: spec.BaseDir, Host: host, Port: spec.Port,
			DeviceInfo: spec.DeviceInfo, LogSink: sink,
			KeepRunningWithoutAccount: prefix,
		}
		if configure != nil {
			configure(&options)
		}
		pool.lanes = append(pool.lanes, NewSupervisor(options))
	}
	return pool
}

func (pool *Pool) Lanes() []*Supervisor { return append([]*Supervisor(nil), pool.lanes...) }
func (pool *Pool) Specs() []LaneSpec    { return append([]LaneSpec(nil), pool.specs...) }
func (pool *Pool) Lane(index int) *Supervisor {
	return pool.lanes[index]
}
func (pool *Pool) RippingLane() *Supervisor { return pool.lanes[0] }

func (pool *Pool) Running() bool {
	for _, lane := range pool.lanes {
		if lane.Running() {
			return true
		}
	}
	return false
}

func (pool *Pool) Servable() bool {
	for _, lane := range pool.lanes {
		if lane.Servable() {
			return true
		}
	}
	return false
}

func (pool *Pool) FailureDetail() string {
	if pool.Servable() {
		return ""
	}
	for _, lane := range pool.lanes {
		if detail := lane.FailureDetail(); detail != "" {
			return detail
		}
	}
	return ""
}

func (pool *Pool) PID() int {
	if len(pool.lanes) != 1 {
		return 0
	}
	return pool.lanes[0].PID()
}

func (pool *Pool) BoundPort() int {
	if pool.routerPort != 0 {
		return pool.routerPort
	}
	return pool.lanes[0].BoundPort()
}

func (pool *Pool) Start(ctx context.Context) error {
	type result struct{ err error }
	results := make([]result, len(pool.lanes))
	var wg sync.WaitGroup
	for index, lane := range pool.lanes {
		wg.Add(1)
		go func(index int, lane *Supervisor) {
			defer wg.Done()
			results[index].err = lane.Start(ctx)
		}(index, lane)
	}
	wg.Wait()
	failures := 0
	var first error
	for index, result := range results {
		if result.err != nil {
			failures++
			if first == nil {
				first = result.err
			}
			if pool.logSink != nil {
				pool.logSink(fmt.Sprintf("[%s] did not start: %v", pool.specs[index].ID(), result.err))
			}
		}
	}
	if failures == 0 || pool.Running() {
		return nil
	}
	return SupervisorError{fmt.Sprintf("%s (%d) failed to start: %v", pool.specs[0].ID(), pool.specs[0].Port, first)}
}

func (pool *Pool) Stop(ctx context.Context) error {
	var wg sync.WaitGroup
	for _, lane := range pool.lanes {
		wg.Add(1)
		go func(lane *Supervisor) {
			defer wg.Done()
			_ = lane.Stop(ctx)
		}(lane)
	}
	wg.Wait()
	return nil
}

func (pool *Pool) LaneReadiness(ctx context.Context) []Readiness {
	readiness := make([]Readiness, len(pool.lanes))
	var wg sync.WaitGroup
	for index, lane := range pool.lanes {
		wg.Add(1)
		go func(index int, lane *Supervisor) {
			defer wg.Done()
			readiness[index] = ObserveReadiness(ctx, lane)
		}(index, lane)
	}
	wg.Wait()
	return readiness
}

func (pool *Pool) ReadyView(ctx context.Context, specs []LaneSpec) ReadinessView {
	readiness := pool.LaneReadiness(ctx)
	view := ReadinessView{Ports: []int{}, States: map[int]string{}}
	for index, state := range readiness {
		port := specs[index].Port
		view.States[port] = state.Kind
		if state.Kind == "serving" {
			view.Ports = append(view.Ports, port)
		}
	}
	return view
}

func (pool *Pool) WaitUntilUnavailable(ctx context.Context) Readiness {
	for {
		readiness := pool.LaneReadiness(ctx)
		servable := false
		last := Readiness{Kind: "down", Detail: "the wrapper process exited"}
		for _, state := range readiness {
			if state.Kind == "serving" || state.Kind == "no-account" {
				servable = true
			}
			if state.Kind == "fatal" {
				last = state
			} else if last.Kind != "fatal" && (state.Kind == "down" || state.Kind == "unreachable") {
				last = state
			}
		}
		if !servable {
			return last
		}
		select {
		case <-ctx.Done():
			return Readiness{Kind: "unreachable", Detail: ctx.Err().Error()}
		case <-timeAfter(PollInterval):
		}
	}
}

func timeAfter(duration time.Duration) <-chan time.Time { return time.After(duration) }
