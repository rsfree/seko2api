package main

// retention.go — 保留期清理（P1）：任务库与产物的保留策略。
//
// 规则（均可配，默认值见 config.go）：
//   - task_retention_days（默认 7）：创建时间早于保留期的**终态**任务（succeeded / failed / expired / cancelled）
//     从任务库删除，其转存产物文件一并删除；同一期限也清理 `/v1/videos` 内存任务表。
//   - task_max_count（默认 2000）：任务总数超过上限时，从最旧的终态任务开始删，直到不超限。
//   - 产物目录里「任务记录已不存在」的孤儿 mp4（早于保留期）与残留的 .ark-artifact-*.tmp（>1h）一并清理。
//   - 缺创建时间（CreatedAt<=0）的脏记录、非终态任务不参与清理（宁可留，不误删仍在跑的任务）。
//
// 触发：后台常驻循环——启动即扫一次，此后每 10 分钟一次；与 ark worker 是否开启无关。

import (
	"context"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const (
	retentionSweepInterval = 10 * time.Minute
	retentionOrphanAge     = time.Hour // 孤儿/临时文件至少这么久未改动才删（避开刚写完尚未落库的窗口）
)

type retentionReport struct {
	TasksPurged    int
	VideosPurged   int
	FilesRemoved   int
	OrphansRemoved int
	BytesFreed     int64
}

// retentionEligible：有创建时间且已终态的任务才可被保留策略清理。
func retentionEligible(t *ArkTask) bool {
	return t != nil && t.CreatedAt > 0 && arkIsTerminal(t.Status)
}

func (svc *Service) retentionLoop(ctx context.Context) {
	svc.runRetentionSweep(time.Now())
	tick := time.NewTicker(retentionSweepInterval)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-tick.C:
			svc.runRetentionSweep(now)
		}
	}
}

func (svc *Service) runRetentionSweep(now time.Time) {
	rep, err := svc.retentionSweep(now)
	if err != nil {
		log.Printf("retention: sweep failed: %v", err)
		return
	}
	if rep.TasksPurged+rep.VideosPurged+rep.FilesRemoved+rep.OrphansRemoved > 0 {
		log.Printf("retention: purged tasks=%d videos=%d artifact_files=%d orphan_files=%d bytes_freed=%d",
			rep.TasksPurged, rep.VideosPurged, rep.FilesRemoved, rep.OrphansRemoved, rep.BytesFreed)
	}
}

// artifactFileInfo 返回产物文件大小；不存在 / 未开启转存 → (0, false)。
func (svc *Service) artifactFileInfo(id string) (int64, bool) {
	if !svc.cfg.ArtifactEnabled() || id == "" {
		return 0, false
	}
	st, err := os.Stat(svc.artifactPath(id))
	if err != nil || st.IsDir() {
		return 0, false
	}
	return st.Size(), true
}

func (svc *Service) retentionSweep(now time.Time) (retentionReport, error) {
	var rep retentionReport
	if svc.cfg == nil || svc.ark == nil {
		return rep, nil
	}
	keep := svc.cfg.TaskRetention()
	maxCount := svc.cfg.TaskMaxCount
	if keep <= 0 && maxCount <= 0 {
		return rep, nil
	}
	cutoff := int64(0)
	if keep > 0 {
		cutoff = now.Add(-keep).Unix()
	}

	// ---- 1) 选待清理任务：先按保留期，再按条数上限（最旧终态优先） ----
	tasks := svc.ark.orderedTasks() // 新 → 旧
	var purge []string
	purged := map[string]bool{}
	if keep > 0 {
		for _, t := range tasks {
			if retentionEligible(t) && t.CreatedAt < cutoff {
				purge = append(purge, t.ID)
				purged[t.ID] = true
			}
		}
	}
	if maxCount > 0 && len(tasks)-len(purge) > maxCount {
		need := len(tasks) - len(purge) - maxCount
		for i := len(tasks) - 1; i >= 0 && need > 0; i-- {
			t := tasks[i]
			if purged[t.ID] || !retentionEligible(t) {
				continue
			}
			purge = append(purge, t.ID)
			purged[t.ID] = true
			need--
		}
	}
	if len(purge) > 0 {
		n, err := svc.ark.DeleteMany(purge)
		if err != nil {
			return rep, err
		}
		rep.TasksPurged = n
		if n > 0 {
			// 先删记录再删文件：中途崩溃留下孤儿文件，由下面孤儿清理兜底。
			for _, id := range purge {
				if size, ok := svc.artifactFileInfo(id); ok {
					rep.BytesFreed += size
					rep.FilesRemoved++
				}
				svc.removeArkArtifact(id)
			}
		}
	}

	// ---- 2) /v1/videos 内存任务表（只活在进程内，同样按保留期淘汰） ----
	if keep > 0 {
		svc.videoMu.Lock()
		for id, vt := range svc.videos {
			if vt != nil && vt.CreatedAt > 0 && vt.CreatedAt < cutoff {
				delete(svc.videos, id)
				rep.VideosPurged++
			}
		}
		svc.videoMu.Unlock()
	}

	// ---- 3) 产物目录：孤儿 mp4 与残留临时文件 ----
	if keep > 0 && svc.cfg.ArtifactEnabled() {
		entries, err := os.ReadDir(svc.cfg.ArtifactDir)
		if err == nil {
			orphanBefore := now.Add(-retentionOrphanAge).Unix()
			for _, e := range entries {
				if e.IsDir() {
					continue
				}
				name := e.Name()
				info, ierr := e.Info()
				if ierr != nil {
					continue
				}
				isTmp := strings.HasPrefix(name, ".ark-artifact-") && strings.HasSuffix(name, ".tmp")
				isMP4 := strings.HasSuffix(name, ".mp4")
				if !isTmp && !isMP4 {
					continue
				}
				mt := info.ModTime().Unix()
				if isTmp {
					if mt >= orphanBefore {
						continue
					}
				} else {
					id := strings.TrimSuffix(name, ".mp4")
					if _, ok := svc.ark.Get(id); ok {
						continue // 有记录的文件：归任务清理管
					}
					if mt >= cutoff {
						continue // 未过保留期
					}
				}
				if err := os.Remove(filepath.Join(svc.cfg.ArtifactDir, name)); err != nil {
					continue
				}
				rep.OrphansRemoved++
				rep.BytesFreed += info.Size()
			}
		}
	}
	return rep, nil
}
