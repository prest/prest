package rowjson

import (
	"database/sql"
	"math"
)

type Collector struct {
	charge func(int64) error
	out    []map[string]any
	names  map[string]string
	paid   int64
}

func NewCollector(charge func(int64) error) *Collector {
	return &Collector{charge: charge, out: []map[string]any{}, names: map[string]string{}}
}

func (c *Collector) Add(rows *sql.Rows) (int, error) {
	out, _, _, err := scan(rows, math.MaxInt, 0, c.header, c.charge)
	if err != nil {
		return 0, err
	}
	c.out = append(c.out, out...)
	return len(out), nil
}

func (c *Collector) header(cols []string) error {
	unseen := map[string]struct{}{}
	for _, name := range cols {
		if _, ok := c.names[name]; !ok {
			unseen[name] = struct{}{}
		}
	}
	need := headerCost(max(len(cols), len(c.names)+len(unseen)))
	if need > c.paid {
		if err := c.charge(need - c.paid); err != nil {
			return err
		}
		c.paid = need
	}
	for name := range unseen {
		c.names[name] = name
	}
	for i, name := range cols {
		cols[i] = c.names[name]
	}
	return nil
}

func (c *Collector) Bytes() ([]byte, error) { return Marshal(c.out, c.charge) }
