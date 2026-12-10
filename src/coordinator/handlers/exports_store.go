// Copyright (C) 2025 Homer Server Contributors
//
// This program is free software: you can redistribute it and/or modify
// it under the terms of the GNU Affero General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.

package handlers

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"os"
	"sync"
	"time"
)

// Local exports follow the limits of the shared (stateless) store: they expire
// after a day and one user keeps at most ten.
const (
	localExportTTL          = 24 * time.Hour
	maxLocalExportsPerOwner = 10
)

var errLocalExportLimit = errors.New("local export limit reached")

type exportJob struct {
	Owner       string
	ID          string
	Type        string
	Status      string
	DownloadURL string
	FilePath    string
	ContentType string
	CreatedAt   time.Time
}

func (j exportJob) expired(now time.Time) bool {
	return !j.CreatedAt.IsZero() && now.Sub(j.CreatedAt) > localExportTTL
}

type ExportStore struct {
	mu   sync.RWMutex
	jobs map[string]exportJob

	dirOnce sync.Once
	dir     string
	dirErr  error
}

func NewExportStore() *ExportStore {
	return &ExportStore{
		jobs: make(map[string]exportJob),
	}
}

// exportDir returns a directory only this process can read, created on first
// use. A fixed name under the shared temp directory could be created first by
// another local account, which would then read every export written into it.
func (s *ExportStore) exportDir() (string, error) {
	s.dirOnce.Do(func() {
		s.dir, s.dirErr = os.MkdirTemp("", "homer-exports-")
	})
	return s.dir, s.dirErr
}

func (s *ExportStore) Create(exportType string) exportJob {
	job := exportJob{
		ID:        newExportID(),
		Type:      exportType,
		Status:    "pending",
		CreatedAt: time.Now().UTC(),
	}
	s.mu.Lock()
	s.jobs[job.ID] = job
	s.mu.Unlock()
	return job
}

// Add registers a new job for its owner. Expired jobs are dropped first, with
// their files. It returns errLocalExportLimit when the owner already holds
// maxLocalExportsPerOwner unexpired jobs.
func (s *ExportStore) Add(job exportJob) error {
	now := time.Now()
	s.mu.Lock()
	defer s.mu.Unlock()
	owned := 0
	for id, existing := range s.jobs {
		if existing.expired(now) {
			s.removeLocked(id)
			continue
		}
		if existing.Owner == job.Owner {
			owned++
		}
	}
	if owned >= maxLocalExportsPerOwner {
		return errLocalExportLimit
	}
	s.jobs[job.ID] = job
	return nil
}

func (s *ExportStore) Get(id string) (exportJob, bool) {
	s.mu.RLock()
	job, ok := s.jobs[id]
	s.mu.RUnlock()
	if ok && job.expired(time.Now()) {
		s.Delete(id)
		return exportJob{}, false
	}
	return job, ok
}

func (s *ExportStore) Update(job exportJob) {
	s.mu.Lock()
	s.jobs[job.ID] = job
	s.mu.Unlock()
}

// Delete removes a job and its file.
func (s *ExportStore) Delete(id string) {
	s.mu.Lock()
	s.removeLocked(id)
	s.mu.Unlock()
}

func (s *ExportStore) removeLocked(id string) {
	job, ok := s.jobs[id]
	if !ok {
		return
	}
	delete(s.jobs, id)
	if job.FilePath != "" {
		_ = os.Remove(job.FilePath)
	}
}

func newExportID() string {
	buf := make([]byte, 16)
	if _, err := rand.Read(buf); err != nil {
		return hex.EncodeToString([]byte(time.Now().UTC().String()))
	}
	return hex.EncodeToString(buf)
}
