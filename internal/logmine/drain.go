// Package logmine turns log lines into templates with Drain (He et al., "Drain: An Online Log Parsing Approach
// with Fixed Depth Tree", ICWS 2017), our own implementation because Loki's is AGPL. Lines are first reduced to
// their message, and variables such as numbers, IDs and addresses are masked, so templates stay few.
package logmine

import (
	"sort"
	"strconv"
	"strings"
	"unicode"
)

// Wildcard marks a variable token in a template.
const Wildcard = "<*>"

// Drain settings. They follow the paper and Drain3's defaults.
const (
	depth       = 4   // tree depth, including the root and leaf levels
	similarity  = 0.4 // share of equal tokens for a line to join a cluster
	maxChildren = 100 // per tree node; more go under a wildcard branch
	maxTokens   = 64  // tokens beyond this are joined into the last, so a huge line doesn't make a huge template
)

// Cluster is one template and how often it was seen.
type Cluster struct {
	ID     int
	Tokens []string
	Count  int
	// Path is where the cluster sits in the tree, which depends on the line that created it rather than on its
	// template. It's stored so a restored cluster goes back to the same place.
	Path []string
}

// Template renders the cluster's tokens.
func (c *Cluster) Template() string { return strings.Join(c.Tokens, " ") }

type node struct {
	children map[string]*node
	clusters []*Cluster
}

func newNode() *node { return &node{children: map[string]*node{}} }

// Miner is a Drain parse tree. It isn't safe for concurrent use.
type Miner struct {
	root   *node
	byID   map[int]*Cluster
	nextID int
}

// New returns an empty miner.
func New() *Miner { return &Miner{root: newNode(), byID: map[int]*Cluster{}, nextID: 1} }

// Cluster returns the cluster with id, or nil.
func (m *Miner) Cluster(id int) *Cluster { return m.byID[id] }

// Clusters returns every cluster, in ID order.
func (m *Miner) Clusters() []*Cluster {
	out := make([]*Cluster, 0, len(m.byID))
	for _, c := range m.byID {
		out = append(out, c)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// Len returns the number of clusters.
func (m *Miner) Len() int { return len(m.byID) }

// Add places a message, already reduced and masked by Prepare, in a cluster. It returns the cluster and whether
// the cluster is new.
func (m *Miner) Add(message string) (*Cluster, bool) {
	tokens := tokenize(message)
	leaf, path := m.leaf(tokens)
	best, bestSim, bestParams := (*Cluster)(nil), -1.0, -1
	for _, c := range leaf.clusters {
		sim, params := score(c.Tokens, tokens)
		if sim > bestSim || (sim == bestSim && params > bestParams) {
			best, bestSim, bestParams = c, sim, params
		}
	}
	if best != nil && bestSim >= similarity {
		for i, t := range tokens {
			if best.Tokens[i] != t {
				best.Tokens[i] = Wildcard
			}
		}
		best.Count++
		return best, false
	}
	c := &Cluster{ID: m.nextID, Tokens: tokens, Count: 1, Path: path}
	m.nextID++
	leaf.clusters = append(leaf.clusters, c)
	m.byID[c.ID] = c
	return c, true
}

// Restore puts a cluster from storage back into the tree under its own ID, at the path it was stored with.
func (m *Miner) Restore(id int, template string, path []string, count int) {
	c := &Cluster{ID: id, Tokens: tokenize(template), Count: count, Path: path}
	n := m.root
	for _, key := range path {
		n = child(n, key)
	}
	n.clusters = append(n.clusters, c)
	m.byID[id] = c
	if id >= m.nextID {
		m.nextID = id + 1
	}
}

// leaf walks the tree by token count and the first tokens, creating nodes as needed. It returns the leaf and the
// keys that lead to it.
func (m *Miner) leaf(tokens []string) (*node, []string) {
	path := []string{lengthKey(len(tokens))}
	n := child(m.root, path[0])
	for i := 0; i < depth-2 && i < len(tokens); i++ {
		key := tokens[i]
		if hasDigit(key) || key == Wildcard {
			key = Wildcard
		}
		if _, ok := n.children[key]; !ok && len(n.children) >= maxChildren {
			key = Wildcard
		}
		n = child(n, key)
		path = append(path, key)
	}
	return n, path
}

func child(n *node, key string) *node {
	c, ok := n.children[key]
	if !ok {
		c = newNode()
		n.children[key] = c
	}
	return c
}

func lengthKey(n int) string { return "#" + strconv.Itoa(n) }

// score is the share of positions where the template and the line agree, and how many wildcards the template has.
func score(template, tokens []string) (float64, int) {
	if len(template) != len(tokens) {
		return 0, 0
	}
	if len(tokens) == 0 {
		return 1, 0
	}
	same, params := 0, 0
	for i, t := range template {
		switch t {
		case Wildcard:
			params++
		case tokens[i]:
			same++
		}
	}
	return float64(same) / float64(len(tokens)), params
}

func tokenize(s string) []string {
	f := strings.Fields(s)
	if len(f) > maxTokens {
		f = append(f[:maxTokens-1], strings.Join(f[maxTokens-1:], " "))
	}
	return f
}

func hasDigit(s string) bool {
	return strings.IndexFunc(s, unicode.IsDigit) >= 0
}
