package scheduler

import (
	"context"
	"sync"
	"time"

	"github.com/cybertec-postgresql/pg_timetable/internal/config"
	"github.com/cybertec-postgresql/pg_timetable/internal/log"
	"github.com/cybertec-postgresql/pg_timetable/internal/otel"
	"github.com/cybertec-postgresql/pg_timetable/internal/pgengine"
)

// the main loop period. Should be 60 (sec) for release configuration. Set to 10 (sec) for debug purposes
const refetchTimeout = 60

// time given to cancelled chains to stop and log their tasks during termination
var abortTimeout = 2 * programWaitDelay

// the min capacity of chains channels
const minChannelCapacity = 1024

// RunStatus specifies the current status of execution
type RunStatus int

const (
	// RunningStatus specifies the scheduler is in the main loop processing chains
	RunningStatus RunStatus = iota
	// ContextCancelledStatus specifies the context has been cancelled probably due to timeout
	ContextCancelledStatus
	// Shutdown specifies proper termination of the session
	ShutdownStatus
)

// Scheduler is the main class for running the tasks
type Scheduler struct {
	pgengine    *pgengine.PgEngine
	l           log.LoggerIface
	chainsChan  chan Chain         // channel for passing chains to workers
	ichainsChan chan IntervalChain // channel for passing interval chains to workers

	exclusiveMutex sync.RWMutex //read-write mutex for running regular and exclusive chains

	activeChains     map[int]func() // map of chain ID with context cancel() function to abort chain by request
	activeChainMutex sync.Mutex

	intervalChains     map[int]IntervalChain // map of active chains, updated every minute
	intervalChainMutex sync.Mutex

	shutdown chan struct{} // closed when shutdown is called
	draining chan struct{} // closed on termination, workers stop picking up new chains
	provider *otel.Provider
	status   RunStatus
}

// New returns a new instance of Scheduler
func New(pge *pgengine.PgEngine, logger log.LoggerIface, provider *otel.Provider) *Scheduler {
	return &Scheduler{
		l:              logger,
		pgengine:       pge,
		chainsChan:     make(chan Chain, max(minChannelCapacity, pge.Resource.CronWorkers*2)),
		ichainsChan:    make(chan IntervalChain, max(minChannelCapacity, pge.Resource.IntervalWorkers*2)),
		activeChains:   make(map[int]func()), //holds cancel() functions to stop chains
		intervalChains: make(map[int]IntervalChain),
		shutdown:       make(chan struct{}),
		draining:       make(chan struct{}),
		provider:       provider,
		status:         RunningStatus,
	}
}

// Shutdown terminates the current session
func (sch *Scheduler) Shutdown() {
	close(sch.shutdown)
}

// Config returns the current configuration for application
func (sch *Scheduler) Config() config.CmdOptions {
	return sch.pgengine.CmdOptions
}

// IsReady returns True if the scheduler is in the main loop processing chains
func (sch *Scheduler) IsReady() bool {
	return sch.status == RunningStatus
}

func (sch *Scheduler) StartChain(ctx context.Context, chainID int) error {
	return sch.processAsyncChain(ctx, ChainSignal{
		ConfigID: chainID,
		Command:  "START",
		Ts:       time.Now().Unix()})
}

func (sch *Scheduler) StopChain(ctx context.Context, chainID int) error {
	return sch.processAsyncChain(ctx, ChainSignal{
		ConfigID: chainID,
		Command:  "STOP",
		Ts:       time.Now().Unix()})
}

// Run executes jobs. Returns RunStatus why it terminated.
// There are only two possibilities: dropped connection and cancelled context.
func (sch *Scheduler) Run(ctx context.Context) RunStatus {
	// create sleeping workers waiting data on channel
	// workers outlive ctx to let running chains finish during termination
	workCtx, abort := context.WithCancel(context.WithoutCancel(ctx))
	defer abort()
	var workers sync.WaitGroup
	for w := 1; w <= sch.Config().Resource.CronWorkers; w++ {
		workers.Go(func() { sch.chainWorker(workCtx, sch.chainsChan) })
	}
	for w := 1; w <= sch.Config().Resource.IntervalWorkers; w++ {
		workers.Go(func() { sch.intervalChainWorker(workCtx, sch.ichainsChan) })
	}
	ctx = log.WithLogger(ctx, sch.l)

	/*
		Loop forever or until we ask it to stop.
		First loop fetches notifications.
		Main loop works every refetchTimeout seconds and runs chains.
	*/
	sch.l.Info("Accepting asynchronous chains execution requests...")
	go sch.retrieveAsyncChainsAndRun(ctx)

	if sch.Config().Start.Debug { //run blocking notifications receiving
		sch.pgengine.HandleNotifications(ctx)
		sch.drain(&workers, abort)
		return ContextCancelledStatus
	}

	sch.l.Debug("Checking for @reboot task chains...")
	sch.retrieveChainsAndRun(ctx, true)

	// Use ticker for strict intervals
	ticker := time.NewTicker(refetchTimeout * time.Second)
	defer ticker.Stop()
	for {
		sch.l.Debug("Checking for task chains...")
		go sch.retrieveChainsAndRun(ctx, false)
		sch.l.Debug("Checking for interval task chains...")
		go sch.retrieveIntervalChainsAndRun(ctx)

		select {
		case <-ticker.C:
			// pass
		case <-ctx.Done():
			sch.status = ContextCancelledStatus
			sch.drain(&workers, abort)
		case <-sch.shutdown:
			sch.status = ShutdownStatus
			sch.terminateChains()
		}
		if sch.status != RunningStatus {
			return sch.status
		}
	}
}

// isDraining reports whether termination has started
func (sch *Scheduler) isDraining() bool {
	select {
	case <-sch.draining:
		return true
	default:
		return false
	}
}

// drain lets running chains finish within the shutdown timeout, then aborts the rest
func (sch *Scheduler) drain(workers *sync.WaitGroup, abort context.CancelFunc) {
	close(sch.draining)
	done := make(chan struct{})
	go func() {
		workers.Wait()
		close(done)
	}()
	if timeout := time.Duration(sch.Config().Resource.ShutdownTimeout) * time.Second; timeout > 0 {
		sch.l.WithField("timeout", timeout).Info("Waiting for running chains to finish...")
		select {
		case <-done:
			return
		case <-time.After(timeout):
			sch.l.Warn("Shutdown timeout expired, aborting running chains")
		}
	}
	abort()
	select {
	case <-done:
	case <-time.After(abortTimeout):
		sch.l.Error("Running chains did not stop in time")
	}
}
