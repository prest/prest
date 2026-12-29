package queryplan

type Operation string

const (
	OpSeqScan         Operation = "seq_scan"
	OpParallelSeqScan Operation = "parallel_seq_scan"
	OpIndexScan       Operation = "index_scan"
	OpJoin            Operation = "join"
	OpOther           Operation = "other"
)

type Node struct {
	Operation Operation
	NodeType  string
	Relation  string
	Schema    string
	TotalCost float64
	Rows      float64
	Children  []Node
}

func (n *Node) Walk(fn func(*Node) bool) bool {
	if n == nil {
		return true
	}
	if !fn(n) {
		return false
	}
	for i := range n.Children {
		if !n.Children[i].Walk(fn) {
			return false
		}
	}
	return true
}
