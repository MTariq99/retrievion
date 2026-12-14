package web

import (
	"encoding/json"
	"errors"
	"time"

	"github.com/mtariq99/retrievion/models"
)

type Snapshot struct {
	URL       string              `json:"url"`
	FinalURL  string              `json:"final_url"`
	Title     string              `json:"title"`
	FetchedAt time.Time           `json:"fetched_at"`
	Sections  []models.WebSection `json:"sections"`
}

func (s *Snapshot) Marshal() ([]byte, error) { return json.Marshal(s) }

func ParseSnapshot(data []byte) (*Snapshot, error) {
	var s Snapshot
	if err := json.Unmarshal(data, &s); err != nil {
		return nil, err
	}
	if len(s.Sections) == 0 {
		return nil, errors.New("web: snapshot has no content")
	}
	return &s, nil
}
