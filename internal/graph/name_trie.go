package graph

import "context"

// Sibling and child offsets address a compact arena. Node zero is the
// root and also the sentinel for absent children. A terminal stores ID+1.
type nameNode struct {
	letter                rune
	child, next, terminal uint32
}
type nameTrie []nameNode

func (tree *nameTrie) insert(key string, id int) {
	if len(*tree) == 0 {
		*tree = append(*tree, nameNode{})
	}
	var parent uint32
	for _, c := range key {
		nodes := *tree
		child := nodes[parent].child
		for child != 0 && nodes[child].letter != c {
			child = nodes[child].next
		}
		if child == 0 {
			child = uint32(len(nodes))
			*tree = append(nodes, nameNode{letter: c, next: nodes[parent].child})
			(*tree)[parent].child = child
		}
		parent = child
	}
	(*tree)[parent].terminal = uint32(id + 1)
}

// Incremental optimal string alignment, equivalent to GoGPUtils'
// DamerauLevenshteinDistance. A query and each observed span have at most
// 32 runes. Reuse rows across siblings and prune above the edit bound.
func (tree nameTrie) walk(ctx context.Context, key string, edits int, visit func(int, int) bool) bool {
	if len(tree) == 0 {
		return true
	}
	q := []rune(key)
	if len(q) > 32 {
		return false
	}
	var rows [33][33]int
	for j := 0; j <= len(q); j++ {
		rows[0][j] = j
	}
	var walk func(uint32, int, rune) bool
	walk = func(index uint32, i int, prior rune) bool {
		for ; index != 0; index = tree[index].next {
			if ctx.Err() != nil {
				return false
			}
			node := tree[index]
			row, prev := &rows[i], &rows[i-1]
			row[0] = i
			least := i
			for j, ch := range q {
				cost := 1
				if node.letter == ch {
					cost = 0
				}
				d := min(prev[j+1]+1, row[j]+1, prev[j]+cost)
				if i > 1 && j > 0 && node.letter == q[j-1] && prior == ch {
					d = min(d, rows[i-2][j-1]+cost)
				}
				row[j+1] = d
				least = min(least, d)
			}
			if least > edits {
				continue
			}
			if d := row[len(q)]; node.terminal != 0 && d <= edits && !visit(int(node.terminal-1), d) {
				return false
			}
			if node.child != 0 && i < 32 && !walk(node.child, i+1, node.letter) {
				return false
			}
		}
		return true
	}
	return walk(tree[0].child, 1, 0)
}
