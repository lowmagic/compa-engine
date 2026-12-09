package engine

import (
	"bufio"
	"context"
	"fmt"
	"sort"
	"strings"
	"time"
	"unicode"

	"github.com/lowmagic/compa-engine/engine/text"
	"github.com/lowmagic/compa-engine/internal/collect"
	"github.com/lowmagic/compa-engine/internal/evidence"
)

const (
	toolSearch = "evidence.search"

	searchPassageLines   = 25
	searchItemMaxBytes   = 2 << 20
	searchTotalMaxBytes  = 32 << 20
	searchCandidatePool  = 30
	searchDefaultResults = 8
	searchMaxResults     = 20
)

type searchPassage struct {
	id       string
	typ      string
	totLines int64
	from, to int
	lines    []string
}

func (p searchPassage) docText() string {
	return strings.Join(p.lines, "\n")
}

// searchEvidence ranks passages across the case's stored, non-withdrawn
// evidence using an on-demand SQLite TEMP FTS5 virtual table (BM25), then
// optionally reorders top passages with Options.Reranker when configured.
func searchEvidence(ctx context.Context, e *Engine, c *openCase, out func(string) bool, p map[string]any) (collect.Record, []linesRead) {
	started := time.Now()
	query := strings.TrimSpace(strParam(p, "query"))
	if query == "" {
		return collect.Unavailable(toolWhat(toolSearch, p), "the search query is empty"), nil
	}
	ftsQuery := sanitizeFTS5Query(query)
	if ftsQuery == "" {
		return collect.Unavailable(toolWhat(toolSearch, p), "the search query holds no searchable terms"), nil
	}
	kind := strings.TrimSpace(strParam(p, "type"))
	limit := min(max(intParam(p, "max", searchDefaultResults), 1), searchMaxResults)

	if err := ensureEvidenceFTS(ctx, c, out); err != nil {
		return collect.Unavailable(toolWhat(toolSearch, p), err.Error()), nil
	}

	pool := max(searchCandidatePool, limit*2)
	candidates, err := queryEvidenceFTS(ctx, c, out, ftsQuery, kind, pool)
	if err != nil {
		return collect.Unavailable(toolWhat(toolSearch, p), "searching stored evidence: "+err.Error()), nil
	}

	if len(candidates) == 0 {
		msg := fmt.Sprintf("0 passages matched %q in stored evidence\n", query)
		return toolResult(toolSearch, p, nil, started, []byte(msg), false), nil
	}

	if e != nil && e.reranker != nil && len(candidates) > 1 {
		docs := make([]string, len(candidates))
		for i, cand := range candidates {
			docs[i] = cand.docText()
		}
		if order, ok := e.rerankTexts(ctx, c, query, docs, min(limit, len(candidates))); ok {
			reordered := make([]searchPassage, 0, len(order))
			for _, idx := range order {
				reordered = append(reordered, candidates[idx])
			}
			candidates = reordered
		}
	}
	if len(candidates) > limit {
		candidates = candidates[:limit]
	}

	var (
		b       strings.Builder
		given   []linesRead
		readSet = map[string]bool{}
		cut     bool
	)
	for _, sp := range candidates {
		var block strings.Builder
		fmt.Fprintf(&block, "== %s (%s, %s): lines %d–%d\n", sp.id, sp.typ, text.Plural(int(sp.totLines), "line"), sp.from, sp.to)
		for idx, line := range sp.lines {
			fmt.Fprintf(&block, "%d: %s\n", sp.from+idx, line)
		}
		if b.Len() > 0 && b.Len()+block.Len() > toolMaxBytes {
			cut = true
			break
		}
		b.WriteString(block.String())
		given = append(given, linesRead{id: sp.id, from: sp.from, to: sp.to})
		readSet[sp.id] = true
	}
	read := make([]string, 0, len(readSet))
	for id := range readSet {
		read = append(read, id)
	}
	sort.Strings(read)
	return toolResult(toolSearch, p, read, started, []byte(b.String()), cut), given
}

func queryEvidenceFTS(ctx context.Context, c *openCase, out func(string) bool, ftsQuery, kind string, pool int) ([]searchPassage, error) {
	rows, err := c.st.DB().QueryContext(ctx, `
		SELECT item_id, item_type, item_lines, from_line, to_line, body
		FROM temp.evidence_fts
		WHERE evidence_fts MATCH ?
		ORDER BY bm25(evidence_fts, 0.0, 0.0, 0.0, 0.0, 0.0, 2.0, 1.0)
		LIMIT ?`, ftsQuery, pool*2)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var candidates []searchPassage
	for rows.Next() {
		var (
			sp   searchPassage
			body string
		)
		if err := rows.Scan(&sp.id, &sp.typ, &sp.totLines, &sp.from, &sp.to, &body); err != nil {
			return nil, err
		}
		if out(sp.id) || (kind != "" && sp.typ != kind) {
			continue
		}
		sp.lines = strings.Split(body, "\n")
		candidates = append(candidates, sp)
		if len(candidates) >= pool {
			break
		}
	}
	return candidates, rows.Err()
}

func readIndexedEvidenceIDs(ctx context.Context, c *openCase) (map[string]bool, error) {
	rows, err := c.st.DB().QueryContext(ctx, `SELECT item_id FROM temp.evidence_fts_indexed`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	indexed := map[string]bool{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		indexed[id] = true
	}
	return indexed, rows.Err()
}

func ensureEvidenceFTS(ctx context.Context, c *openCase, out func(string) bool) error {
	db := c.st.DB()
	if _, err := db.ExecContext(ctx, `
		CREATE TABLE IF NOT EXISTS temp.evidence_fts_indexed (
			item_id TEXT PRIMARY KEY
		);
		CREATE VIRTUAL TABLE IF NOT EXISTS temp.evidence_fts USING fts5(
			item_id UNINDEXED,
			item_type UNINDEXED,
			item_lines UNINDEXED,
			from_line UNINDEXED,
			to_line UNINDEXED,
			header,
			body,
			tokenize='unicode61'
		);`); err != nil {
		return fmt.Errorf("preparing evidence search index: %w", err)
	}

	indexed, err := readIndexedEvidenceIDs(ctx, c)
	if err != nil {
		return err
	}

	all, err := c.ev.List()
	if err != nil {
		return err
	}
	var toIndex []evidence.Item
	for _, it := range all {
		// Skip previous evidence_search / evidence_grep / evidence_list outputs so search indexes primary evidence.
		if indexed[it.Ref.ID] || out(it.Ref.ID) || isEvidenceToolOutput(it) {
			continue
		}
		toIndex = append(toIndex, it)
	}
	if len(toIndex) == 0 {
		return nil
	}

	budget := searchTotalMaxBytes
	for _, it := range toIndex {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if budget <= 0 {
			break
		}
		header := strings.TrimSpace(it.Ref.Type + " " + it.Ref.Provenance.Source + " " + it.Location + " " + it.Note)
		passages, scanned, err := readSearchPassages(ctx, c, it.Ref.ID, min(searchItemMaxBytes, budget))
		if err != nil {
			continue
		}
		budget -= scanned
		for _, ps := range passages {
			if _, err := db.ExecContext(ctx, `
				INSERT INTO temp.evidence_fts (item_id, item_type, item_lines, from_line, to_line, header, body)
				VALUES (?, ?, ?, ?, ?, ?, ?)`,
				it.Ref.ID, it.Ref.Type, it.Size.Lines, ps.from, ps.to, header, strings.Join(ps.lines, "\n")); err != nil {
				return err
			}
		}
		if _, err := db.ExecContext(ctx, `INSERT OR IGNORE INTO temp.evidence_fts_indexed (item_id) VALUES (?)`, it.Ref.ID); err != nil {
			return err
		}
	}
	return nil
}

func isEvidenceToolOutput(it evidence.Item) bool {
	if it.Collection == nil {
		return false
	}
	switch it.Collection.What.TestID {
	case toolList, toolRead, toolGrep, toolSearch:
		return true
	}
	return false
}

func readSearchPassages(ctx context.Context, c *openCase, id string, maxBytes int) ([]searchPassage, int, error) {
	r, err := c.ev.Open(id)
	if err != nil {
		return nil, 0, err
	}
	defer r.Close()
	br := bufio.NewReaderSize(r, 64<<10)
	var (
		out     []searchPassage
		cur     []string
		from    = 1
		scanned = 0
	)
	flush := func(to int) {
		if len(cur) == 0 {
			return
		}
		out = append(out, searchPassage{id: id, from: from, to: to, lines: cur})
		cur = nil
	}
	for lineNo := 1; ; lineNo++ {
		if ctx.Err() != nil {
			return nil, scanned, ctx.Err()
		}
		line, err := text.ReadLine(br, lineMaxBytes)
		if err != nil && line == "" {
			flush(lineNo - 1)
			break
		}
		scanned += len(line) + 1
		if len(cur) == 0 {
			from = lineNo
		}
		cur = append(cur, line)
		if len(cur) >= searchPassageLines {
			flush(lineNo)
		}
		if err != nil || scanned >= maxBytes {
			flush(lineNo)
			break
		}
	}
	return out, scanned, nil
}

// sanitizeFTS5Query extracts alphanumeric/underscore tokens from arbitrary
// free text and quotes each token for SQLite FTS5 using OR matching so BM25
// scores passages holding the most and rarest query terms highest without
// ever tripping FTS5 syntax errors on colons, hyphens or quotes.
func sanitizeFTS5Query(q string) string {
	var tokens []string
	seen := map[string]bool{}
	var cur strings.Builder
	flush := func() {
		if cur.Len() == 0 {
			return
		}
		tok := cur.String()
		cur.Reset()
		low := strings.ToLower(tok)
		if len(low) < 2 && (len(low) == 0 || !unicode.IsDigit(rune(low[0]))) {
			return
		}
		if seen[low] {
			return
		}
		seen[low] = true
		tokens = append(tokens, `"`+tok+`"`)
	}
	for _, r := range q {
		if unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_' {
			cur.WriteRune(r)
		} else {
			flush()
		}
	}
	flush()
	if len(tokens) > 24 {
		tokens = tokens[:24]
	}
	return strings.Join(tokens, " OR ")
}
