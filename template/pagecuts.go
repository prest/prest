package template

const PageCutsKey = "_page_cuts"

type PageCuts struct {
	clauses []string
}

func (c *PageCuts) Clauses() []string {
	if c == nil {
		return nil
	}
	return c.clauses
}

func takePageCuts(data map[string]interface{}) *PageCuts {
	cuts, _ := data[PageCutsKey].(*PageCuts)
	delete(data, PageCutsKey)
	return cuts
}
