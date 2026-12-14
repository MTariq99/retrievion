package models

type WebSection struct {
	Heading string `json:"heading"`
	Level   int    `json:"level"`
	Text    string `json:"text"`
}

// Extracted is the readable content of one page.
type Extracted struct {
	Title    string
	Sections []WebSection
}
