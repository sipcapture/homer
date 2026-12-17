// Copyright (C) 2025 Homer Server Contributors
//
// This program is free software: you can redistribute it and/or modify
// it under the terms of the GNU Affero General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.

package metrics

import (
	"strings"
	"sync"
	"unicode/utf8"
)

const (
	maxAgentLabelLen      = 64
	defaultMaxAgentLabels = 1000
	// maxAgentLabelsHardCap bounds prometheus.max_agent_labels so a huge
	// configured value cannot allocate an oversized map at startup.
	maxAgentLabelsHardCap = 100_000
	// labelLimiterMapHint caps the initial map capacity hint; the map still
	// grows up to the configured max as labels are seen.
	labelLimiterMapHint = 1024
	labelOther          = "other"
	labelUnknown        = "unknown"
)

// allowedSIPMethods is the closed set of CSeq methods accepted as Prometheus labels.
var allowedSIPMethods = map[string]struct{}{
	"INVITE": {}, "ACK": {}, "BYE": {}, "CANCEL": {}, "REGISTER": {},
	"OPTIONS": {}, "PRACK": {}, "SUBSCRIBE": {}, "NOTIFY": {}, "PUBLISH": {},
	"INFO": {}, "REFER": {}, "MESSAGE": {}, "UPDATE": {},
}

// sanitizeLabel makes a Prometheus label value safe: valid UTF-8, trimmed,
// rune-safe length cap, and a non-empty fallback.
func sanitizeLabel(v string, maxBytes int) string {
	v = strings.ToValidUTF8(v, "\uFFFD")
	v = strings.TrimSpace(v)
	if v == "" {
		return labelUnknown
	}
	v = strings.TrimSpace(truncateUTF8Bytes(v, maxBytes))
	if v == "" {
		return labelUnknown
	}
	return v
}

// truncateUTF8Bytes shortens s to at most maxBytes without splitting a rune.
func truncateUTF8Bytes(s string, maxBytes int) string {
	if maxBytes <= 0 || len(s) <= maxBytes {
		return s
	}
	n := maxBytes
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

// sanitizeSIPMethod returns an allowlisted SIP method or "other".
func sanitizeSIPMethod(v string) string {
	v = strings.ToValidUTF8(v, "\uFFFD")
	v = strings.TrimSpace(v)
	if v == "" {
		return labelOther
	}
	upper := strings.ToUpper(v)
	if _, ok := allowedSIPMethods[upper]; ok {
		return upper
	}
	return labelOther
}

// sanitizeSIPResponse accepts 3-digit SIP status codes in 100–699.
// Allowlisted SIP methods are also kept: the writer historically stores the
// request method in the response field for requests (FirstMethod), so dashboards
// that series on response="INVITE" keep working while arbitrary strings map to "other".
func sanitizeSIPResponse(v string) string {
	v = strings.ToValidUTF8(v, "\uFFFD")
	v = strings.TrimSpace(v)
	if len(v) == 3 {
		ok := true
		for i := 0; i < 3; i++ {
			if v[i] < '0' || v[i] > '9' {
				ok = false
				break
			}
		}
		if ok {
			code := int(v[0]-'0')*100 + int(v[1]-'0')*10 + int(v[2]-'0')
			if code >= 100 && code <= 699 {
				return v
			}
		}
	}
	upper := strings.ToUpper(v)
	if _, ok := allowedSIPMethods[upper]; ok {
		return upper
	}
	return labelOther
}

// sanitizeCause accepts only short digit-only Q.850 cause values.
func sanitizeCause(v string) string {
	v = strings.ToValidUTF8(v, "\uFFFD")
	v = strings.TrimSpace(v)
	if v == "" || len(v) > 3 {
		return labelOther
	}
	for i := 0; i < len(v); i++ {
		if v[i] < '0' || v[i] > '9' {
			return labelOther
		}
	}
	return v
}

// labelLimiter bounds the number of distinct label values kept in memory.
// Values beyond max are mapped to "other".
type labelLimiter struct {
	mu   sync.Mutex
	seen map[string]struct{}
	max  int
}

func clampMaxAgentLabels(max int) int {
	if max <= 0 {
		return defaultMaxAgentLabels
	}
	if max > maxAgentLabelsHardCap {
		return maxAgentLabelsHardCap
	}
	return max
}

func newLabelLimiter(max int) *labelLimiter {
	max = clampMaxAgentLabels(max)
	hint := max
	if hint > labelLimiterMapHint {
		hint = labelLimiterMapHint
	}
	return &labelLimiter{
		seen: make(map[string]struct{}, hint),
		max:  max,
	}
}

// Get returns v if it was already seen or capacity remains; otherwise "other".
func (l *labelLimiter) Get(v string) string {
	if l == nil {
		return v
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if _, ok := l.seen[v]; ok {
		return v
	}
	if len(l.seen) >= l.max {
		return labelOther
	}
	l.seen[v] = struct{}{}
	return v
}
