package batchvalues

import (
	"errors"
	"fmt"
	"math"
)

const (
	CellsPerRecord = 100
	CellCost       = 32
	MaxColumns     = 4096
	KindRecords    = "records"
	KindCells      = "cells"
	KindColumns    = "columns"
)

var ErrNotArray = errors.New("batch body must be a JSON array")

type LimitError struct {
	Kind string
	Max  int
}

func (e *LimitError) Error() string {
	switch e.Kind {
	case KindCells:
		return fmt.Sprintf("batch exceeds the limit of %d cells (records x columns)", e.Max)
	case KindColumns:
		return fmt.Sprintf("record exceeds the limit of %d columns", e.Max)
	}
	return fmt.Sprintf("batch exceeds the limit of %d records", e.Max)
}

func CheckCells(records, columns, maxRecords int) error {
	limit := saturatingMul(maxRecords, CellsPerRecord)
	if saturatingMul(records, columns) > limit {
		return &LimitError{Kind: KindCells, Max: limit}
	}
	return nil
}

func ChargeCells(charge func(int64) error, records, columns int) error {
	if charge == nil {
		return nil
	}
	cells := saturatingMul(records, columns)
	if err := charge(int64(saturatingMul(cells, CellCost))); err != nil {
		return fmt.Errorf("batchvalues: charge refused: %w", err)
	}
	return nil
}

func saturatingMul(a, b int) int {
	if a <= 0 || b <= 0 {
		return 0
	}
	if a > math.MaxInt/b {
		return math.MaxInt
	}
	return a * b
}
