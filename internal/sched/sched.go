// Package sched 定时调度：每分钟扫一遍 jobs，到点就跑。
// cron_spec 支持 "10m" "1h" "6h" "24h" 这类简易间隔。
package sched

import (
	"fmt"
	"strconv"
	"strings"
	"time"

	"hfhub/internal/store"
	"hfhub/internal/sync"
)

type Scheduler struct {
	St     *store.Store
	Runner *syncer.Runner
	stop   chan struct{}
}

func New(st *store.Store, r *syncer.Runner) *Scheduler {
	return &Scheduler{St: st, Runner: r, stop: make(chan struct{})}
}

// ValidCompress 校验压缩选项
func ValidCompress(v string) bool {
	switch v {
	case "", "zip", "targz":
		return true
	}
	return false
}

// ParseInterval 解析 "30m"/"2h"/"24h"/"1440s" 为 duration；非法返回 0
func ParseInterval(spec string) time.Duration {	spec = strings.TrimSpace(strings.ToLower(spec))
	if spec == "" {
		return 0
	}
	unit := time.Minute
	numStr := spec
	switch {
	case strings.HasSuffix(spec, "s"):
		unit = time.Second
		numStr = strings.TrimSuffix(spec, "s")
	case strings.HasSuffix(spec, "m"):
		unit = time.Minute
		numStr = strings.TrimSuffix(spec, "m")
	case strings.HasSuffix(spec, "h"):
		unit = time.Hour
		numStr = strings.TrimSuffix(spec, "h")
	case strings.HasSuffix(spec, "d"):
		unit = 24 * time.Hour
		numStr = strings.TrimSuffix(spec, "d")
	default:
		return 0
	}
	n, err := strconv.Atoi(strings.TrimSpace(numStr))
	if err != nil || n <= 0 {
		return 0
	}
	return time.Duration(n) * unit
}

func (s *Scheduler) Start() {
	go func() {
		t := time.NewTicker(30 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-s.stop:
				return
			case <-t.C:
				s.tick()
			}
		}
	}()
}

func (s *Scheduler) Stop() { close(s.stop) }

func (s *Scheduler) tick() {
	now := time.Now()
	for _, job := range s.St.ListJobs() {
		if !job.Enabled {
			continue
		}
		iv := ParseInterval(job.CronSpec)
		if iv <= 0 {
			continue
		}
		// 到期判定：last_run + interval <= now
		due := true
		if job.LastRun != "" {
			if lr, err := time.Parse(time.RFC3339, job.LastRun); err == nil {
				due = lr.Add(iv).Before(now) || lr.Add(iv).Equal(now)
			}
		}
		next := now.Add(iv)
		if job.LastRun != "" {
			if lr, err := time.Parse(time.RFC3339, job.LastRun); err == nil {
				next = lr.Add(iv)
			}
		}
		s.St.SetJobNextRun(job.ID, next.Format(time.RFC3339))
		if !due {
			continue
		}
		if !s.St.TryLockJob(job.ID) {
			continue
		}
		go func(id string) {
			defer s.St.UnlockJob(id)
			s.St.SetJobStatus(id, "running", "")
			res := s.Runner.RunJob(s.St.GetJob(id))
			if len(res.Errors) > 0 {
				s.St.SetJobStatus(id, "error", fmt.Sprintf("%d 个错误: %s", len(res.Errors), res.Errors[0]))
			} else {
				s.St.SetJobStatus(id, "ok", fmt.Sprintf("上传 %d / 跳过 %d / 排除 %d", res.Uploaded, res.Skipped, res.Excluded))
			}
		}(job.ID)
	}
}

// RunNow 手动触发一次（API 用）
func (s *Scheduler) RunNow(id string) error {	job := s.St.GetJob(id)
	if job == nil {
		return fmt.Errorf("任务不存在")
	}
	if !s.St.TryLockJob(id) {
		return fmt.Errorf("任务正在执行中")
	}
	go func() {
		defer s.St.UnlockJob(id)
		s.St.SetJobStatus(id, "running", "")
		res := s.Runner.RunJob(job)
		if len(res.Errors) > 0 {
			s.St.SetJobStatus(id, "error", fmt.Sprintf("%d 个错误: %s", len(res.Errors), res.Errors[0]))
		} else {
			s.St.SetJobStatus(id, "ok", fmt.Sprintf("上传 %d / 跳过 %d / 排除 %d", res.Uploaded, res.Skipped, res.Excluded))
		}
	}()
	return nil
}
