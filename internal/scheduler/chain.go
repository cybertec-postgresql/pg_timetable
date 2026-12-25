package scheduler

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/cybertec-postgresql/pg_timetable/internal/log"
	"github.com/cybertec-postgresql/pg_timetable/internal/pgengine"
	pgx "github.com/jackc/pgx/v5"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

type (
	Chain       = pgengine.Chain
	ChainSignal = pgengine.ChainSignal
)

// SendChain sends chain to the channel for workers
func (sch *Scheduler) SendChain(c Chain) {
	select {
	case sch.chainsChan <- c:
		sch.l.WithField("chain", c).Debug("Sent chain to the execution channel")
	default:
		sch.l.WithField("chain", c).Error("Failed to send chain to the execution channel")
	}
}

// Lock locks the chain in exclusive or non-exclusive mode
func (sch *Scheduler) Lock(exclusiveExecution bool) {
	if exclusiveExecution {
		sch.exclusiveMutex.Lock()
	} else {
		sch.exclusiveMutex.RLock()
	}
}

// Unlock releases the lock after the chain execution
func (sch *Scheduler) Unlock(exclusiveExecution bool) {
	if exclusiveExecution {
		sch.exclusiveMutex.Unlock()
	} else {
		sch.exclusiveMutex.RUnlock()
	}
}

func (sch *Scheduler) retrieveAsyncChainsAndRun(ctx context.Context) {
	for {
		chainSignal := sch.pgengine.WaitForChainSignal(ctx)
		if chainSignal.ConfigID == 0 {
			return
		}
		err := sch.processAsyncChain(ctx, chainSignal)
		if err != nil {
			sch.l.WithError(err).Error("Could not process async chain command")
		}
	}
}

func (sch *Scheduler) processAsyncChain(ctx context.Context, chainSignal ChainSignal) error {
	switch chainSignal.Command {
	case "START":
		var c Chain
		if err := sch.pgengine.SelectChain(ctx, &c, chainSignal.ConfigID); err != nil {
			return fmt.Errorf("cannot start chain with ID: %d; %w", chainSignal.ConfigID, err)
		}
		go func() {
			select {
			case <-ctx.Done():
				return
			case <-time.After(time.Duration(chainSignal.Delay) * time.Second):
				sch.SendChain(c)
			}
		}()
	case "STOP":
		sch.activeChainMutex.Lock()
		cancel, ok := sch.activeChains[chainSignal.ConfigID]
		sch.activeChainMutex.Unlock()
		if ok {
			cancel()
			return nil
		}
		return fmt.Errorf("cannot stop chain with ID: %d. No running chain found", chainSignal.ConfigID)
	}
	return nil
}

func (sch *Scheduler) retrieveChainsAndRun(ctx context.Context, reboot bool) {
	var err error
	var headChains []Chain
	msg := "Retrieve scheduled chains to run"
	if reboot {
		msg += " @reboot"
	}
	if reboot {
		err = sch.pgengine.SelectRebootChains(ctx, &headChains)
	} else {
		err = sch.pgengine.SelectChains(ctx, &headChains)
	}
	if err != nil {
		sch.l.WithError(err).Error("Could not query pending tasks")
		return
	}
	headChainsCount := len(headChains)
	sch.l.WithField("count", headChainsCount).Info(msg)
	// now we can loop through the chains
	for _, c := range headChains {
		// if the number of chains pulled for execution is high, try to spread execution to avoid spikes
		if headChainsCount > sch.Config().Resource.CronWorkers*refetchTimeout {
			time.Sleep(time.Duration(refetchTimeout*1000/headChainsCount) * time.Millisecond)
		}
		sch.SendChain(c)
	}
}

func (sch *Scheduler) addActiveChain(id int, cancel context.CancelFunc) {
	sch.activeChainMutex.Lock()
	sch.activeChains[id] = cancel
	sch.activeChainMutex.Unlock()
}

func (sch *Scheduler) deleteActiveChain(id int) {
	sch.activeChainMutex.Lock()
	delete(sch.activeChains, id)
	sch.activeChainMutex.Unlock()
}

func (sch *Scheduler) terminateChains() {
	sch.activeChainMutex.Lock()
	for id, cancel := range sch.activeChains {
		sch.l.WithField("chain", id).Debug("Terminating chain...")
		cancel()
	}
	sch.activeChainMutex.Unlock()
	for {
		time.Sleep(1 * time.Second) // give some time to terminate chains gracefully
		sch.activeChainMutex.Lock()
		remaining := len(sch.activeChains)
		sch.activeChainMutex.Unlock()
		if remaining == 0 {
			return
		}
		sch.l.Debugf("Still active chains running: %d", remaining)
	}
}

func (sch *Scheduler) chainWorker(ctx context.Context, chains <-chan Chain) {
	for {
		select {
		case <-ctx.Done(): //check context with high priority
			return
		default:
			select {
			case chain := <-chains:
				chainL := sch.l.WithField("chain", chain)
				chainContext := log.WithLogger(ctx, chainL)
				if !sch.pgengine.InsertChainRunStatus(ctx, chain.ChainID, chain.MaxInstances) {
					chainL.Info("Cannot proceed. Sleeping")
					continue
				}
				chainL.Info("Starting chain")
				sch.Lock(chain.ExclusiveExecution)
				chainContext, cancel := context.WithCancel(chainContext)
				sch.addActiveChain(chain.ChainID, cancel)
				sch.executeChain(chainContext, chain)
				sch.removeChainRunStatus(chainContext, chain.ChainID)
				sch.deleteActiveChain(chain.ChainID)
				cancel()
				sch.Unlock(chain.ExclusiveExecution)
			case <-ctx.Done():
				return
			}

		}
	}
}

func getTimeoutContext(ctx context.Context, globalTimeout int, customTimeout int) (context.Context, context.CancelFunc) {
	timeout := cmp.Or(customTimeout, globalTimeout)
	if timeout > 0 {
		return context.WithTimeout(ctx, time.Millisecond*time.Duration(timeout))
	}
	return ctx, nil
}

// removeChainRunStatus frees the chain's active_chain slot. Runs detached so it
// survives a cancelled scheduler context and cannot hang on a dead database.
func (sch *Scheduler) removeChainRunStatus(ctx context.Context, chainID int) {
	bctx, cancel := log.DetachedContext(ctx)
	defer cancel()
	sch.pgengine.RemoveChainRunStatus(bctx, chainID)
}

func (sch *Scheduler) executeOnErrorHandler(ctx context.Context, chain Chain) {
	if ctx.Err() != nil || chain.OnError == "" {
		return
	}
	l := sch.l.WithField("chain", chain)
	l.Info("Starting error handling")
	tx, _, err := sch.pgengine.StartTransaction(ctx)
	if err != nil {
		l.WithError(err).Info("Error handler failed")
		return
	}
	sch.pgengine.SetCurrentTaskContext(ctx, tx, chain.ChainID, 0)
	_, err = tx.Exec(ctx, chain.OnError)
	if err = cmp.Or(err, tx.Commit(ctx)); err != nil {
		l.WithError(err).Info("Error handler failed")
		return
	}
	l.Info("Error handler executed successfully")
}

/* execute a chain of tasks */
func (sch *Scheduler) executeChain(ctx context.Context, chain Chain) {
	var ChainTasks []pgengine.ChainTask
	var vxid int64

	// OTel tracing: create root span for this chain execution
	chainStart := time.Now()
	tracer := sch.provider.Tracer()
	ctx, chainSpan := tracer.Start(ctx, "chain.execute",
		trace.WithAttributes(
			attribute.Int("chain.id", chain.ChainID),
			attribute.String("chain.name", chain.ChainName),
			attribute.String("client.name", sch.Config().ClientName),
		))
	defer chainSpan.End()
	sch.provider.RecordChainStarted(ctx, sch.Config().ClientName)

	chainCtx, cancel := getTimeoutContext(ctx, sch.Config().Resource.ChainTimeout, chain.Timeout)
	if cancel != nil {
		defer cancel()
	}

	chainL := sch.l.WithField("chain", chain)
	chainFailed := func(l log.LoggerIface, tx pgx.Tx, err error, msg string) {
		l.WithError(err).Error(msg)
		chainSpan.SetStatus(codes.Error, msg)
		lctx := log.WithLogger(ctx, l)
		if tx != nil {
			bctx, cancel := log.DetachedContext(lctx)
			sch.pgengine.RollbackTransaction(bctx, tx)
			cancel()
		}
		sch.provider.RecordChainFailed(context.WithoutCancel(lctx), sch.Config().ClientName)
		sch.executeOnErrorHandler(lctx, chain) // skipped if the chain was stopped
	}

	tx, vxid, err := sch.pgengine.StartTransaction(chainCtx)
	if err != nil {
		chainFailed(chainL, nil, err, "Chain failed to start")
		return
	}
	chainL = chainL.WithField("vxid", vxid)

	err = sch.pgengine.GetChainElements(chainCtx, &ChainTasks, chain.ChainID)
	if err != nil {
		chainFailed(chainL, tx, err, "Chain failed to load tasks")
		return
	}

	/* now we can loop through every element of the task chain */
	for _, task := range ChainTasks {
		task.ChainID = chain.ChainID
		task.Vxid = vxid
		l := chainL.WithField("task", task)
		l.Info("Starting task")
		taskCtx := log.WithLogger(chainCtx, l)
		err = sch.executeTask(taskCtx, tx, &task)
		if err != nil {
			l.WithError(err).Error("Task execution failed")
		} else {
			l.Info("Task executed successfully")
		}

		if err != nil {
			if !task.IgnoreError {
				chainFailed(l, tx, err, "Chain failed")
				return
			}
			l.Info("Ignoring task failure")
		}
	}
	// commit even if the chain was stopped meanwhile: all its tasks have succeeded
	if err = tx.Commit(log.WithLogger(context.WithoutCancel(ctx), chainL)); err != nil {
		chainFailed(chainL, nil, err, "Chain failed to commit")
		return
	}
	sch.provider.RecordChainDuration(ctx, time.Since(chainStart).Seconds(), sch.Config().ClientName)
	chainL.Info("Chain executed successfully")
	sch.provider.RecordChainCompleted(ctx, sch.Config().ClientName)
	if chain.SelfDestruct {
		bctx, cancel := log.DetachedContext(log.WithLogger(ctx, chainL))
		defer cancel()
		sch.pgengine.DeleteChain(bctx, chain.ChainID)
	}
}

/* execute a task */
func (sch *Scheduler) executeTask(ctx context.Context, tx pgx.Tx, task *pgengine.ChainTask) error {
	var (
		paramValues []string
		err         error
		cancel      context.CancelFunc
	)

	// OTel tracing: create child span for this task execution
	tracer := sch.provider.Tracer()
	ctx, taskSpan := tracer.Start(ctx, "task.execute",
		trace.WithAttributes(
			attribute.String("task.name", task.Command),
			attribute.String("task.kind", task.Kind),
		))
	defer taskSpan.End()

	l := log.GetLogger(ctx)
	err = sch.pgengine.GetChainParamValues(ctx, &paramValues, task)
	if err != nil {
		l.WithError(err).Error("cannot fetch parameters values for chain: ", err)
		return err
	}

	ctx, cancel = getTimeoutContext(ctx, sch.Config().Resource.TaskTimeout, task.Timeout)
	if cancel != nil {
		defer cancel()
	}

	task.StartedAt = time.Now()
	switch task.Kind {
	case "SQL":
		err = sch.pgengine.ExecuteSQLTask(ctx, tx, task, paramValues)
	case "PROGRAM":
		if sch.pgengine.NoProgramTasks {
			l.Info("Program task execution skipped")
			return errors.New("program tasks execution is disabled")
		}
		err = sch.ExecuteProgramCommand(ctx, task, paramValues)
	case "BUILTIN":
		err = sch.executeBuiltinTask(ctx, task, paramValues)
	}
	returnCode := 0
	if err != nil {
		returnCode = -1
		taskSpan.RecordError(err)
		taskSpan.SetStatus(codes.Error, err.Error())
	}
	taskSpan.SetAttributes(attribute.Int("task.return_code", returnCode))
	sch.provider.RecordTaskExecuted(ctx, sch.Config().ClientName, task.Kind)
	return err
}
