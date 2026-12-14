package ingestion

import (
	"context"
	"fmt"
	"io"
	"strings"

	"github.com/mtariq99/retrievion/internal/connectors/web"
	"github.com/mtariq99/retrievion/internal/errs"
	"github.com/mtariq99/retrievion/models"
)

type SnapshotJSONParser struct {
	maxBytes int64
}

func NewSnapshotJSONParser() *SnapshotJSONParser {
	return &SnapshotJSONParser{
		maxBytes: 10 << 20, // 10 MiB
	}
}

func (p *SnapshotJSONParser) Parse(ctx context.Context, r io.Reader, mimeType string) (*models.ParsedDocument, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	data, err := readAllLimited(r, p.maxBytes)
	if err != nil {
		return nil, err
	}

	snap, err := web.ParseSnapshot(data)
	if err != nil {
		return nil, fmt.Errorf("%w: invalid webpage snapshot: %v", errs.ErrPermanent, err)
	}

	title := strings.TrimSpace(snap.Title)
	doc := &models.ParsedDocument{}
	parts := make([]string, 0, len(snap.Sections)+1)

	if title != "" {
		parts = append(parts, title)
	}

	for _, ws := range snap.Sections {
		body := strings.TrimSpace(ws.Text)
		if body == "" {
			continue
		}
		heading := strings.TrimSpace(ws.Heading)

		doc.Sections = append(doc.Sections, models.Section{
			Title:   heading,
			Content: body,
		})

		if heading != "" {
			parts = append(parts, heading+"\n\n"+body)
		} else {
			parts = append(parts, body)
		}
	}

	if len(doc.Sections) == 0 {
		return nil, fmt.Errorf("%w: webpage snapshot has only empty sections", errs.ErrPermanent)
	}

	for i := range doc.Sections {
		if doc.Sections[i].Title == "" {
			doc.Sections[i].Title = title
		}
	}

	doc.Content = strings.Join(parts, "\n\n")
	return doc, nil
}
