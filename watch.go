package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
)

func runWatch(o options) error {
	statePath := filepath.Join(o.cache, "fnactor-state.db")
	store, err := openWatchStore(statePath)
	if err != nil {
		return err
	}
	defer store.Close()
	fmt.Printf("[WATCH] 状态数据库：%s。新演员和检索规则变化的记录会重新评估；仍缺资料的已完成记录每 7 天复查，失败任务按退避间隔重试。\n", statePath)

	base := strings.TrimSpace(os.Getenv("FNOS_URL"))
	if base == "" {
		return fmt.Errorf("请设置 FNOS_URL，例如 http://127.0.0.1:5666")
	}
	if err := validateFnOSURL(base); err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	client := NewFnOSClient(base, os.Getenv("FNOS_USERNAME"), os.Getenv("FNOS_PASSWORD"), os.Getenv("FNOS_TOKEN"))
	if err := client.Login(ctx); err != nil {
		return err
	}
	upstream := NewUpstream()
	providers := NewProviderService(upstream, o.cache, o.refresh)
	defer providers.Close()
	fmt.Printf("\n[WATCH] 监控已启动，首轮检查全库，之后每 %s 检查新增演员；日志输出到 Docker 标准日志。\n", o.watchInterval)
	for {
		if err := processNewActors(ctx, client, providers, upstream, o, store); err != nil {
			fmt.Fprintf(os.Stderr, "[WARN] 监控本轮失败：%v\n", err)
		}
		wait := o.watchInterval
		if retryWait, found, err := store.NextPendingDelay(ctx, time.Now()); err != nil {
			return err
		} else if found && retryWait < wait {
			wait = retryWait
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			fmt.Println("\n[WATCH] 监控已停止")
			return nil
		case <-timer.C:
		}
	}
}

func processNewActors(ctx context.Context, client *FnOSClient, providers *ProviderService, upstream *Upstream, o options, store *watchStore) error {
	upstream.ResetPause()
	if err := providers.loadNameAliases(); err != nil {
		return err
	}
	current, err := collectTasks(o)
	if err != nil {
		return err
	}
	dueTasks := make([]task, 0)
	now := time.Now()
	states, err := store.LoadStates(ctx)
	if err != nil {
		return err
	}
	for _, item := range current {
		key := taskIdentity(item)
		if key == "" {
			continue
		}
		revision := providers.lookupRevision(item.name, item.lookupAliases...)
		missing := item.person != nil && item.hasMissingFields
		state, found := states[key]
		if watchStateDue(state, found, revision, missing, now) {
			dueTasks = append(dueTasks, item)
		}
	}
	if len(dueTasks) == 0 {
		fmt.Printf("\n=^._.^= [IDLE] 本轮检查完成，没有需要处理的新增或待重试演员。\n\n")
		return nil
	}
	fmt.Printf("\n[SCAN] 发现 %d 个待处理或到达重试时间的演员，开始自动处理。\n", len(dueTasks))
	roundCtx, cancelRound := context.WithCancelCause(ctx)
	defer cancelRound(nil)
	jobs := make(chan task)
	workers := min(o.concurrency, len(dueTasks))
	if workers < 1 {
		workers = 1
	}
	var wg sync.WaitGroup
	var errMu sync.Mutex
	var firstErr error
	recordError := func(err error) {
		errMu.Lock()
		if firstErr == nil {
			firstErr = err
		}
		errMu.Unlock()
	}
	var logMu sync.Mutex
	logLine := func(format string, values ...any) {
		logMu.Lock()
		fmt.Fprintf(os.Stderr, format, values...)
		logMu.Unlock()
	}
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for item := range jobs {
				if context.Cause(roundCtx) != nil {
					continue
				}
				revision := providers.lookupRevision(item.name, item.lookupAliases...)
				err := processActor(roundCtx, client, providers, upstream, item, o)
				pauseErr := upstream.PauseError()
				if pauseErr != nil {
					// 暂停也要记录当前演员状态；用未取消的上下文完成这次写入。
					stateCtx := context.WithoutCancel(roundCtx)
					switch {
					case err == nil:
						// 暂停前已成功处理完的演员仍记为完成。
						if stateErr := store.MarkDone(stateCtx, taskIdentity(item), item.name, time.Now(), revision); stateErr != nil {
							recordError(stateErr)
						}
					case errors.Is(err, context.Canceled):
						// 其他演员触发暂停导致本任务被取消，保留原状态等待下一轮。
					default:
						retryAfter, stateErr := store.MarkFailure(stateCtx, taskIdentity(item), item.name, pauseErr, time.Now(), revision)
						if stateErr != nil {
							recordError(stateErr)
						} else {
							logLine("[RETRY] %s 处理失败，将在 %s 后重试：%v\n", item.name, retryAfter.Round(time.Second), pauseErr)
						}
					}
					cancelRound(pauseErr)
					continue
				}
				if err != nil {
					if context.Cause(roundCtx) != nil {
						continue
					}
					retryAfter, stateErr := store.MarkFailure(roundCtx, taskIdentity(item), item.name, err, time.Now(), revision)
					if stateErr != nil {
						recordError(stateErr)
						continue
					}
					logLine("[RETRY] %s 处理失败，将在 %s 后重试：%v\n", item.name, retryAfter.Round(time.Second), err)
					continue
				}
				if err := store.MarkDone(roundCtx, taskIdentity(item), item.name, time.Now(), revision); err != nil {
					recordError(err)
				}
			}
		}()
	}
dispatch:
	for _, item := range dueTasks {
		select {
		case jobs <- item:
		case <-roundCtx.Done():
			break dispatch
		}
	}
	close(jobs)
	wg.Wait()
	if cause := context.Cause(roundCtx); cause != nil {
		return cause
	}
	errMu.Lock()
	defer errMu.Unlock()
	return firstErr
}

func taskIdentity(item task) string {
	if item.person == nil {
		return ""
	}
	return firstNonempty(item.person.GUID, item.person.TrimID)
}
