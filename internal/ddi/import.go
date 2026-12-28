package ddi

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/csv"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jincaiw/GoDDI/internal/dns/zone"
	"github.com/jincaiw/GoDDI/pkg/csvsafe"
)

var (
	ErrInput = errors.New("invalid CSV input or mapping")
	ErrOwner = errors.New("lease owner unavailable")
)

const MaxBatchRows = 500

type ImportInput struct {
	CSV      string            `json:"csv"`
	Mapping  map[string]string `json:"mapping"`
	Defaults map[string]string `json:"defaults"`
	Action   string            `json:"action"`
	Digest   string            `json:"digest"`
}
type ImportRow struct {
	Line   int    `json:"line"`
	Target string `json:"target"`
	Label  string `json:"label"`
	Action string `json:"action"`
	Issue  string `json:"issue,omitempty"`
	Field  string `json:"field,omitempty"`
}
type UndoStep struct {
	Line     int    `json:"line"`
	Parent   string `json:"parent"`
	Resource string `json:"resource"`
	Undo     string `json:"undo"`
}
type Receipt struct {
	ID        string     `json:"id"`
	Created   int        `json:"created"`
	Unchanged int        `json:"unchanged"`
	Steps     []UndoStep `json:"steps"`
	At        int64      `json:"committed_at"`
}
type ImportReport struct {
	Columns   []string    `json:"columns,omitempty"`
	Fields    []string    `json:"fields,omitempty"`
	Digest    string      `json:"digest,omitempty"`
	Created   int         `json:"created"`
	Unchanged int         `json:"unchanged"`
	Conflicts int         `json:"conflicts"`
	Rows      []ImportRow `json:"rows,omitempty"`
	Applied   bool        `json:"applied"`
	Replayed  bool        `json:"replayed"`
	Receipt   *Receipt    `json:"receipt,omitempty"`
	History   []Receipt   `json:"history,omitempty"`
	ErrorsCSV string      `json:"errors_csv,omitempty"`
}

type Migrator struct {
	DB    *sql.DB
	Live  *sql.DB
	DNS   *zone.RecordManager
	User  string
	Roles []string
}

type batch struct {
	*Migrator
	ctx   context.Context
	tx    *sql.Tx
	owner interface {
		QueryRowContext(context.Context, string, ...any) *sql.Row
	}
	dns    map[string]*zone.ImportBatch
	stamps []string
	seen   map[string]bool
	id     string
}

var importFields = map[string]string{
	"assets":       "site_id space_id subnet_id ip_address name mac_address source observed_at",
	"addresses":    "space_id subnet_id ip_address status mac_address hostname owner device location description",
	"reservations": "space_id scope_id ip_address mac_address hostname description",
	"records":      "zone_id name type value ttl priority comment",
}

type inputRow struct {
	line   int
	values map[string]string
}

func parseImport(in ImportInput, fields []string) ([]string, []inputRow, error) {
	if len(in.CSV) == 0 || len(in.CSV) > 768<<10 || !utf8.ValidString(in.CSV) || strings.IndexByte(in.CSV, 0) >= 0 {
		return nil, nil, ErrInput
	}
	reader := csv.NewReader(strings.NewReader(strings.TrimPrefix(in.CSV, "\ufeff")))
	reader.FieldsPerRecord = -1
	header, err := reader.Read()
	if err != nil || len(header) == 0 || len(header) > 64 {
		return nil, nil, ErrInput
	}
	cols := map[string]int{}
	for i, key := range header {
		key = strings.TrimSpace(key)
		if _, duplicate := cols[key]; duplicate || key == "" || len(key) > 100 {
			return nil, nil, ErrInput
		}
		header[i] = key
		cols[key] = i
	}
	if in.Action == "columns" {
		return header, nil, nil
	}
	allowed := map[string]bool{}
	for _, f := range fields {
		allowed[f] = true
	}
	for f, val := range in.Defaults {
		if !allowed[f] || !strings.HasSuffix(f, "_id") || val == "" || len(val) > 128 || in.Mapping[f] != "" {
			return nil, nil, ErrInput
		}
	}
	mapped := map[string]bool{}
	for f, col := range in.Mapping {
		if _, ok := cols[col]; !ok || !allowed[f] || mapped[col] {
			return nil, nil, ErrInput
		}
		mapped[col] = true
	}
	if len(mapped) == 0 {
		return nil, nil, ErrInput
	}
	var parsed []inputRow
	for {
		cells, err := reader.Read()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil || len(parsed) >= MaxBatchRows {
			return nil, nil, ErrInput
		}
		n, _ := reader.FieldPos(0)
		if len(cells) != len(header) {
			parsed = append(parsed, inputRow{line: n})
			continue
		}
		row := map[string]string{}
		for f, val := range in.Defaults {
			row[f] = val
		}
		for f, col := range in.Mapping {
			cell := strings.TrimSpace(cells[cols[col]])
			row[f] = csvsafe.Unfield(cell)
		}
		parsed = append(parsed, inputRow{n, row})
	}
	if len(parsed) == 0 {
		return nil, nil, ErrInput
	}
	return header, parsed, nil
}

func hashImport(v any) string {
	data, _ := json.Marshal(v)
	h := sha256.Sum256(data)
	return hex.EncodeToString(h[:])
}

// Run stages each row through its owning domain inside one transaction.
// Validation is a rollback, including history and SOA journals. A commit
// recomputes the decisions against the locked store and matches the review.
func (m *Migrator) Run(ctx context.Context, kind string, in ImportInput) (*ImportReport, error) {
	schema, ok := importFields[kind]
	if !ok || m.User == "" || m.DB == nil {
		return nil, ErrInput
	}
	switch in.Action {
	case "history":
		history, err := m.history(ctx, kind)
		if err == nil {
			history.Fields = strings.Fields(schema)
		}
		return history, err
	case "columns", "review":
	case "commit":
		if len(in.Digest) != 64 {
			return nil, ErrStale
		}
	default:
		return nil, ErrInput
	}
	report := &ImportReport{Fields: strings.Fields(schema)}
	header, rows, err := parseImport(in, report.Fields)
	if err != nil {
		return nil, err
	}
	report.Columns = header
	if in.Action == "columns" {
		return report, nil
	}
	payload := hashImport([]any{kind, m.User, in.CSV, in.Mapping, in.Defaults})
	tx, err := m.DB.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	b := &batch{Migrator: m, ctx: ctx, tx: tx, seen: map[string]bool{}, dns: map[string]*zone.ImportBatch{}, id: uuid.NewString()}
	if in.Action == "commit" {
		// Reserve the control writer before the owner writer, like lease promotion.
		if _, err = tx.ExecContext(ctx, "UPDATE ddi_import_batches SET id=id WHERE 0"); err != nil {
			return nil, err
		}
		prior, err := b.prior(kind, in.Digest, payload)
		if err != nil {
			return nil, err
		}
		if prior != nil {
			report.Created, report.Unchanged = prior.Created, prior.Unchanged
			report.Applied, report.Replayed, report.Receipt = true, true, prior
			return report, nil
		}
	}
	if kind == "reservations" {
		release, err := b.bindOwner(in.Action == "commit")
		if err != nil {
			return nil, err
		}
		defer release()
	}
	var steps []UndoStep
	for _, r := range rows {
		if err = ctx.Err(); err != nil {
			return nil, err
		}
		row, step, err := b.stage(kind, r)
		if err != nil {
			return nil, err
		}
		report.Rows = append(report.Rows, row)
		switch row.Action {
		case "create":
			report.Created++
			steps = append(steps, step)
		case "unchanged":
			report.Unchanged++
		default:
			report.Conflicts++
		}
	}
	report.Digest = hashImport([]any{payload, report.Rows, b.stamps})
	if in.Action == "commit" && (report.Digest != in.Digest || report.Conflicts != 0) {
		return nil, ErrStale
	}
	if report.Conflicts > 0 {
		report.ErrorsCSV = exportErrors(report.Rows)
		return report, nil
	}
	var zones []string
	for id, z := range b.dns {
		if !z.Changed() {
			continue
		}
		if err = z.Journal(); err != nil {
			return nil, err
		}
		zones = append(zones, id)
	}
	if in.Action == "review" {
		return report, nil
	}
	report.Applied = true
	if len(steps) == 0 {
		return report, nil
	}
	rec := Receipt{b.id, report.Created, report.Unchanged, steps, time.Now().UnixMilli()}
	data, err := json.Marshal(steps)
	if err != nil {
		return nil, err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO ddi_import_batches(id,actor,kind,input_hash,digest,created,unchanged,steps,committed_at) VALUES(?,?,?,?,?,?,?,?,?)`, rec.ID, m.User, kind, payload, report.Digest, rec.Created, rec.Unchanged, string(data), rec.At)
	if err != nil {
		return nil, err
	}
	if err = tx.Commit(); err != nil {
		return nil, err
	}
	report.Receipt = &rec
	if len(zones) > 0 {
		m.DNS.AfterRecordBatch(zones)
	}
	return report, nil
}

func exportErrors(rows []ImportRow) string {
	var buf bytes.Buffer
	w := csv.NewWriter(&buf)
	_ = w.Write([]string{"line", "target", "object", "field", "issue"})
	for _, r := range rows {
		if r.Action == "conflict" {
			_ = w.Write(csvsafe.Fields([]string{fmt.Sprint(r.Line), r.Target, r.Label, r.Field, r.Issue}))
		}
	}
	w.Flush()
	return buf.String()
}

func readReceipt(row interface{ Scan(...any) error }) (*Receipt, error) {
	var rec Receipt
	var data string
	err := row.Scan(&rec.ID, &rec.Created, &rec.Unchanged, &data, &rec.At)
	if err != nil {
		return nil, err
	}
	if err = json.Unmarshal([]byte(data), &rec.Steps); err != nil {
		return nil, err
	}
	return &rec, nil
}

const receiptQuery = "SELECT id,created,unchanged,steps,committed_at FROM ddi_import_batches WHERE actor=? AND kind=?"

func (b *batch) prior(kind, digest, payload string) (*Receipt, error) {
	rec, err := readReceipt(b.tx.QueryRowContext(b.ctx, receiptQuery+" AND digest=? AND input_hash=?", b.User, kind, digest, payload))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if kind == "records" && !b.mayRead(rec) {
		return nil, ErrStale
	}
	return rec, nil
}

func (m *Migrator) history(ctx context.Context, kind string) (*ImportReport, error) {
	tx, err := m.DB.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	rows, err := tx.QueryContext(ctx, receiptQuery+" ORDER BY committed_at DESC,rowid DESC LIMIT 10", m.User, kind)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var receipts []*Receipt
	for rows.Next() {
		rec, err := readReceipt(rows)
		if err != nil {
			return nil, err
		}
		receipts = append(receipts, rec)
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	b := &batch{Migrator: m, tx: tx, dns: map[string]*zone.ImportBatch{}}
	report := &ImportReport{}
	for _, rec := range receipts {
		if kind != "records" || b.mayRead(rec) {
			report.History = append(report.History, *rec)
		}
	}
	return report, nil
}
