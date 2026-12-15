package progress

import (
	"context"
	"encoding/json"
	"io"
	"strings"
	"sync"
)

// JSON returns an NDJSON processor emitting structured events and log lines.
func JSON(out io.Writer) Processor {
	p := &jsonProcessor{
		enc: json.NewEncoder(out),
	}
	p.writer = &lineWriter{
		emit: func(line string) {
			p.Print(LevelWarn, line)
		},
	}

	return p
}

type jsonProcessor struct {
	mu     sync.Mutex
	enc    *json.Encoder
	writer *lineWriter
}

type jsonEventRecord struct {
	Type     string `json:"type"`
	ID       string `json:"id"`
	ParentID string `json:"parent,omitempty"`
	Status   string `json:"status"`
	Text     string `json:"text,omitempty"`
	Details  string `json:"details,omitempty"`
	Current  int64  `json:"current,omitempty"`
	Total    int64  `json:"total,omitempty"`
	Percent  *int   `json:"percent,omitempty"`
}

type jsonLogRecord struct {
	Type    string `json:"type"`
	Level   string `json:"level"`
	Message string `json:"message"`
}

func (p *jsonProcessor) Start(_ context.Context, _ string) {}

func (p *jsonProcessor) On(events ...Event) {
	p.mu.Lock()
	defer p.mu.Unlock()

	for _, e := range events {
		rec := jsonEventRecord{
			Type:     "event",
			ID:       e.ID,
			ParentID: e.ParentID,
			Status:   e.Status.String(),
			Text:     e.Text,
			Details:  e.Details,
			Current:  e.Current,
			Total:    e.Total,
		}
		if e.Total > 0 {
			pct := int(min(e.Current*100/e.Total, 100))
			rec.Percent = &pct
		} else if e.HasPercent {
			pct := max(0, min(100, e.Percent))
			rec.Percent = &pct
		}
		_ = p.enc.Encode(rec)
	}
}

func (p *jsonProcessor) Print(level Level, line string) {
	p.mu.Lock()
	defer p.mu.Unlock()

	_ = p.enc.Encode(jsonLogRecord{
		Type:    "log",
		Level:   level.String(),
		Message: strings.TrimSuffix(line, "\n"),
	})
}

func (p *jsonProcessor) Writer() io.Writer {
	return p.writer
}

func (p *jsonProcessor) Suspend() {}

func (p *jsonProcessor) Unsuspend() {}

func (p *jsonProcessor) Done(_ bool) {}
