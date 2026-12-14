package web

import (
	"crypto/sha256"
	"encoding/hex"
	"io"
	"strings"

	"github.com/mtariq99/retrievion/models"
	"golang.org/x/net/html"
	"golang.org/x/net/html/atom"
)

type builder struct {
	sections []models.WebSection
	cur      models.WebSection
	para     strings.Builder
	body     []string
}

var skipTags = map[atom.Atom]bool{
	atom.Script: true, atom.Style: true, atom.Noscript: true, atom.Nav: true,
	atom.Header: true, atom.Footer: true, atom.Aside: true, atom.Form: true,
	atom.Iframe: true, atom.Svg: true, atom.Template: true, atom.Button: true,
	atom.Select: true, atom.Head: true,
}

var blockTags = map[atom.Atom]bool{
	atom.P: true, atom.Div: true, atom.Li: true, atom.Ul: true, atom.Ol: true,
	atom.Tr: true, atom.Td: true, atom.Th: true, atom.Table: true, atom.Section: true,
	atom.Article: true, atom.Blockquote: true, atom.Pre: true, atom.Br: true,
	atom.Dd: true, atom.Dt: true, atom.Dl: true, atom.Figure: true, atom.Figcaption: true,
	atom.Main: true,
}

func headingLevel(a atom.Atom) int {
	switch a {
	case atom.H1:
		return 1
	case atom.H2:
		return 2
	case atom.H3:
		return 3
	case atom.H4:
		return 4
	case atom.H5:
		return 5
	case atom.H6:
		return 6
	}
	return 0
}

func Extract(r io.Reader) (*models.Extracted, error) {
	doc, err := html.Parse(r)
	if err != nil {
		return nil, err
	}
	title := strings.TrimSpace(collapse(textOf(findFirst(doc, atom.Title))))

	root := findFirst(doc, atom.Main)
	if root == nil {
		root = findFirst(doc, atom.Article)
	}
	if root == nil {
		root = findFirst(doc, atom.Body)
	}
	if root == nil {
		root = doc
	}

	b := &builder{}
	b.walk(root)
	b.flushParagraph()
	b.closeSection()

	if title == "" {
		for _, section := range b.sections {
			if section.Level == 1 && section.Heading != "" {
				title = section.Heading
				break
			}
		}
	}
	return &models.Extracted{Title: title, Sections: b.sections}, nil
}

func (b *builder) flushParagraph() {
	t := collapse(b.para.String())
	b.para.Reset()
	if t != "" {
		b.body = append(b.body, t)
	}
}

func (b *builder) closeSection() {
	b.flushParagraph()
	text := strings.Join(b.body, "\n\n")
	b.body = nil
	if text != "" || b.cur.Heading != "" {
		if text != "" { // drop heading-only sections: nothing to retrieve
			b.cur.Text = text
			b.sections = append(b.sections, b.cur)
		}
	}
	b.cur = models.WebSection{}
}

func findFirst(n *html.Node, a atom.Atom) *html.Node {
	if n.Type == html.ElementNode && n.DataAtom == a {
		return n
	}
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		if f := findFirst(c, a); f != nil {
			return f
		}
	}
	return nil
}

func collapse(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

func ContentHash(e *models.Extracted) string {
	h := sha256.New()
	h.Write([]byte(e.Title))
	for _, s := range e.Sections {
		h.Write([]byte{0})
		h.Write([]byte(s.Heading))
		h.Write([]byte{0})
		h.Write([]byte(s.Text))
	}
	return hex.EncodeToString(h.Sum(nil))
}

func textOf(n *html.Node) string {
	if n == nil {
		return ""
	}
	var sb strings.Builder
	var rec func(*html.Node)
	rec = func(x *html.Node) {
		if x.Type == html.TextNode {
			sb.WriteString(x.Data)
			sb.WriteByte(' ')
		}
		if x.Type == html.ElementNode && skipTags[x.DataAtom] && x.DataAtom != atom.Title {
			return
		}
		for c := x.FirstChild; c != nil; c = c.NextSibling {
			rec(c)
		}
	}
	rec(n)
	return sb.String()
}

func (b *builder) walk(n *html.Node) {
	switch n.Type {
	case html.TextNode:
		b.para.WriteString(n.Data)
		return
	case html.ElementNode:
		if skipTags[n.DataAtom] {
			return
		}
		if lvl := headingLevel(n.DataAtom); lvl > 0 {
			h := collapse(textOf(n))
			if h == "" {
				return
			}
			b.closeSection()
			b.cur = models.WebSection{Heading: h, Level: lvl}
			return
		}
		block := blockTags[n.DataAtom]
		if block {
			b.flushParagraph()
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			b.walk(c)
		}
		if block {
			b.flushParagraph()
		}
		return
	}
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		b.walk(c)
	}
}
