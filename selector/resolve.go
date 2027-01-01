package selector

import (
	"errors"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/vilox-io/vilox-device/contracts"
)

var ErrHierarchyUnavailable = errors.New("UI_HIERARCHY_UNAVAILABLE")
var ErrFactsUnavailable = errors.New("SELECTOR_FACTS_UNAVAILABLE")

// Resolution contains only certain matches from this actual capture.
// Complete is false when an unknown fact or incomplete scope could change the
// answer. Consumers must not turn that state into absence, a count, or permission
// to dispatch an input.
type Resolution struct {
	Nodes              []contracts.UINode
	Complete           bool
	UnavailableReasons []string
}

type truth uint8

const (
	selectorFalse truth = iota
	selectorUnknown
	selectorTrue
)

func selectorAnd(a, b truth) truth {
	if a == selectorFalse || b == selectorFalse {
		return selectorFalse
	}
	if a == selectorUnknown || b == selectorUnknown {
		return selectorUnknown
	}
	return selectorTrue
}
func selectorOr(a, b truth) truth {
	if a == selectorTrue || b == selectorTrue {
		return selectorTrue
	}
	if a == selectorUnknown || b == selectorUnknown {
		return selectorUnknown
	}
	return selectorFalse
}
func selectorNot(a truth) truth {
	if a == selectorUnknown {
		return a
	}
	if a == selectorTrue {
		return selectorFalse
	}
	return selectorTrue
}

type matchSet struct {
	values  []truth
	outside truth
}

type branch struct {
	parent, end   int
	depth, visits int
	children      []int
}

type evaluator struct {
	nodes           []*contracts.UINode
	hierarchy       []branch
	roots, all      []int
	work, textBytes int
	reasons         map[string]bool
}

func (e *evaluator) tick() error { return e.charge(1) }

func (e *evaluator) charge(visits int) error {
	e.work += visits
	if e.work > contracts.SelectorEvaluationNodes {
		return errors.New("SELECTOR_EVALUATION_BUDGET")
	}
	return nil
}
func (e *evaluator) unavailable(reason string) truth {
	e.reasons[reason] = true
	return selectorUnknown
}
func (e *evaluator) blank() matchSet {
	return matchSet{values: make([]truth, len(e.nodes))}
}
func (e *evaluator) textMatch(text string, matcher *textMatcher) (truth, error) {
	e.textBytes += len(text)
	if e.textBytes > contracts.SelectorEvaluationTextBytes {
		return selectorUnknown, errors.New("SELECTOR_EVALUATION_BUDGET")
	}
	matched := false
	switch matcher.mode {
	case "exact":
		matched = text == matcher.value
	case "contains":
		matched = strings.Contains(text, matcher.value)
	case "regex":
		matched = matcher.regex.MatchString(text)
	}
	if matched {
		return selectorTrue, nil
	}
	return selectorFalse, nil
}
func (e *evaluator) predicate(node contracts.UINode, predicate predicate) (truth, error) {
	if err := e.tick(); err != nil {
		return selectorUnknown, err
	}
	value, known := Attribute(node, predicate.field)
	if !known {
		return e.unavailable("ATTRIBUTE_UNAVAILABLE:" + predicate.field), nil
	}
	if predicate.boolean != nil {
		boolean, ok := value.(bool)
		if !ok {
			return e.unavailable("ATTRIBUTE_UNAVAILABLE:" + predicate.field), nil
		}
		if boolean == *predicate.boolean {
			return selectorTrue, nil
		}
		return selectorFalse, nil
	}
	text, ok := value.(string)
	if !ok {
		return e.unavailable("ATTRIBUTE_UNAVAILABLE:" + predicate.field), nil
	}
	if len(text) > contracts.SelectorTextBytes || !utf8.ValidString(text) {
		return e.unavailable("ATTRIBUTE_TEXT_BUDGET:" + predicate.field), nil
	}
	return e.textMatch(text, predicate.text)
}

// Every scope is either the whole preorder or a complete subtree without
// its root. Preserve the selector budget of scanning that scope: one visit
// per node plus its ancestors, stopping at parent for nodes in the subtree.
func (e *evaluator) descendants(parent int, domain []int) ([]int, error) {
	anchor := e.hierarchy[parent]
	first := e.hierarchy[domain[0]]
	last := e.hierarchy[domain[len(domain)-1]]
	visits := last.visits - first.visits + first.depth + 1
	descendants := e.all[parent+1 : anchor.end]
	return descendants, e.charge(visits - anchor.depth*len(descendants))
}

func (e *evaluator) siblings(index int) []int {
	if parent := e.hierarchy[index].parent; parent >= 0 {
		return e.hierarchy[parent].children
	}
	return e.roots
}

func (e *evaluator) axisCandidates(anchor int, expression *expressionNode) ([]int, error) {
	candidates := []int{}
	if expression.kind == "ancestor" {
		for parent := e.hierarchy[anchor].parent; parent >= 0; parent = e.hierarchy[parent].parent {
			if err := e.tick(); err != nil {
				return nil, err
			}
			candidates = append(candidates, parent)
		}
		return candidates, nil
	}
	siblings := e.siblings(anchor)
	position := -1
	for index, sibling := range siblings {
		if err := e.tick(); err != nil {
			return nil, err
		}
		if sibling == anchor {
			position = index
			break
		}
	}
	if position < 0 {
		return candidates, nil
	}
	if expression.direction == "following" {
		for index := position + 1; index < len(siblings); index++ {
			if err := e.tick(); err != nil {
				return nil, err
			}
			candidates = append(candidates, siblings[index])
		}
		return candidates, nil
	}
	for index := position - 1; index >= 0; index-- {
		if err := e.tick(); err != nil {
			return nil, err
		}
		candidates = append(candidates, siblings[index])
	}
	return candidates, nil
}

// A relation can only return nodes in the current scope. The outside value
// describes missing evidence, never a known node in another subtree.
func (e *evaluator) addRelation(result *matchSet, candidates []int, matches matchSet, anchor truth, expression *expressionNode, complete bool) error {
	index := expression.index
	reverse := index < 0
	if reverse {
		index = -index - 1
	}
	// Count from the requested end. An unknown sibling can shift only the
	// ranks after it, and only within this anchor's candidate group.
	certain, possible := 0, 0
	for offset := range candidates {
		if err := e.tick(); err != nil {
			return err
		}
		if reverse {
			offset = len(candidates) - 1 - offset
		}
		candidate := candidates[offset]
		value := matches.values[candidate]
		if value == selectorFalse {
			continue
		}
		selected := selectorAnd(anchor, value)
		if expression.hasIndex {
			if certain > index {
				break
			}
			if possible < index {
				selected = selectorFalse
			} else if !complete || certain != possible {
				selected = selectorUnknown
			}
			possible++
			if value == selectorTrue {
				certain++
			}
		}
		result.values[candidate] = selectorOr(result.values[candidate], selected)
	}
	return nil
}

func (e *evaluator) evaluateRelation(expression *expressionNode, domain []int, complete bool) (matchSet, error) {
	result := e.blank()
	if !complete {
		result.outside = e.unavailable("HIERARCHY_SCOPE_INCOMPLETE")
	}
	anchorExpr, matchExpr := expression.locator, expression.match
	anchorsIn := domain
	if expression.kind == "child" {
		// The enclosing row may itself be the parent of a scoped child.
		anchorExpr, matchExpr = expression.parent, expression.locator
		anchorsIn = e.all
	}
	anchors, err := e.evaluate(anchorExpr, anchorsIn, complete)
	if err != nil {
		return result, err
	}
	result.outside = selectorOr(result.outside, anchors.outside)
	var matches matchSet
	if matchExpr != nil {
		matches, err = e.evaluate(matchExpr, domain, complete)
		if err != nil {
			return result, err
		}
	} else {
		matches = e.blank()
		for _, index := range domain {
			matches.values[index] = selectorTrue
		}
	}
	for _, anchor := range anchorsIn {
		if anchors.values[anchor] == selectorFalse {
			continue
		}
		candidates := e.hierarchy[anchor].children
		if expression.kind != "child" {
			candidates, err = e.axisCandidates(anchor, expression)
			if err != nil {
				return result, err
			}
		}
		if err := e.addRelation(&result, candidates, matches, anchors.values[anchor], expression, complete); err != nil {
			return result, err
		}
	}
	return result, nil
}

func selectorExists(set matchSet, domain []int) truth {
	value := set.outside
	for _, index := range domain {
		value = selectorOr(value, set.values[index])
	}
	return value
}
func (e *evaluator) evaluate(expression *expressionNode, domain []int, complete bool) (matchSet, error) {
	if err := e.tick(); err != nil {
		return matchSet{}, err
	}
	var outside truth
	if !complete && !expression.anchored {
		outside = e.unavailable("TREE_COMPLETENESS_UNAVAILABLE")
	}
	switch expression.kind {
	case "ancestor", "sibling", "child":
		return e.evaluateRelation(expression, domain, complete)
	case "filter":
		return e.filter(expression, domain, complete)
	}

	result := e.blank()
	result.outside = outside
	switch expression.kind {
	case "":
		for _, index := range domain {
			value := selectorTrue
			for _, predicate := range expression.predicates {
				matched, err := e.predicate(*e.nodes[index], predicate)
				if err != nil {
					return result, err
				}
				value = selectorAnd(value, matched)
				if value == selectorFalse {
					break
				}
			}
			result.values[index] = value
		}
	case "and", "or":
		if expression.kind == "and" {
			for _, index := range domain {
				result.values[index] = selectorTrue
			}
			result.outside = selectorTrue
		}
		for _, child := range expression.children {
			set, err := e.evaluate(child, domain, complete)
			if err != nil {
				return result, err
			}
			for _, index := range domain {
				if err := e.tick(); err != nil {
					return result, err
				}
				if expression.kind == "and" {
					result.values[index] = selectorAnd(result.values[index], set.values[index])
				} else {
					result.values[index] = selectorOr(result.values[index], set.values[index])
				}
			}
			if expression.kind == "and" {
				result.outside = selectorAnd(result.outside, set.outside)
			} else {
				result.outside = selectorOr(result.outside, set.outside)
			}
		}
	case "nth":
		set, err := e.evaluate(expression.locator, domain, complete)
		if err != nil {
			return result, err
		}
		indices := []int{}
		certain := set.outside == selectorFalse
		for _, index := range domain {
			if err := e.tick(); err != nil {
				return result, err
			}
			if set.values[index] == selectorTrue {
				indices = append(indices, index)
			}
			if set.values[index] == selectorUnknown {
				certain = false
			}
		}
		if !certain {
			for _, index := range domain {
				if set.values[index] != selectorFalse {
					result.values[index] = selectorUnknown
				}
			}
			result.outside = selectorUnknown
			e.unavailable("MATCH_SET_INCOMPLETE")
			return result, nil
		}
		result.outside = selectorFalse
		index := expression.index
		if index < 0 {
			index += len(indices)
		}
		if index >= 0 && index < len(indices) {
			result.values[indices[index]] = selectorTrue
		}
	case "descendant":
		ancestors, err := e.evaluate(expression.ancestor, domain, complete)
		if err != nil {
			return result, err
		}
		children, err := e.evaluate(expression.locator, domain, complete)
		if err != nil {
			return result, err
		}
		result.outside = children.outside
		for _, index := range domain {
			if children.values[index] == selectorFalse {
				continue
			}
			ancestor := selectorFalse
			for parent := e.hierarchy[index].parent; parent >= 0; parent = e.hierarchy[parent].parent {
				if err := e.tick(); err != nil {
					return result, err
				}
				ancestor = selectorOr(ancestor, ancestors.values[parent])
			}
			if !complete && ancestor != selectorTrue {
				ancestor = e.unavailable("HIERARCHY_SCOPE_INCOMPLETE")
			}
			result.values[index] = selectorAnd(children.values[index], ancestor)
		}
	}
	return result, nil
}

func (e *evaluator) filter(expression *expressionNode, domain []int, complete bool) (matchSet, error) {
	result, err := e.evaluate(expression.locator, domain, complete)
	if err != nil {
		return result, err
	}
	for _, index := range domain {
		if result.values[index] == selectorFalse {
			continue
		}
		descendants, err := e.descendants(index, domain)
		if err != nil {
			return result, err
		}
		for _, condition := range []struct {
			expression *expressionNode
			negative   bool
		}{{expression.has, false}, {expression.hasNot, true}} {
			if condition.expression == nil {
				continue
			}
			set, err := e.evaluate(condition.expression, descendants, complete)
			if err != nil {
				return result, err
			}
			value := selectorExists(set, descendants)
			if condition.negative {
				value = selectorNot(value)
			}
			result.values[index] = selectorAnd(result.values[index], value)
		}
		if expression.hasText != nil || expression.hasNotText != nil {
			value := selectorTrue
			parts := []string{}
			bytes := -1
			if !complete {
				value = e.unavailable("TEXT_SCOPE_INCOMPLETE")
			}
			for _, position := range e.all[index:e.hierarchy[index].end] {
				node := e.nodes[position]
				available := true
				for _, field := range node.UnavailableFields {
					if field == "text" {
						available = false
					}
				}
				if !available || len(node.Text) > contracts.SelectorTextBytes || !utf8.ValidString(node.Text) {
					value = e.unavailable("ATTRIBUTE_UNAVAILABLE:text")
				}
				if err := e.tick(); err != nil {
					return result, err
				}
				parts = append(parts, node.Text)
				bytes += len(node.Text) + 1
			}
			if value == selectorTrue {
				if bytes > contracts.SelectorEvaluationTextBytes-e.textBytes {
					return result, errors.New("SELECTOR_EVALUATION_BUDGET")
				}
				text := strings.Join(parts, " ")
				for _, condition := range []struct {
					matcher  *textMatcher
					negative bool
				}{{expression.hasText, false}, {expression.hasNotText, true}} {
					if condition.matcher == nil {
						continue
					}
					matched, err := e.textMatch(text, condition.matcher)
					if err != nil {
						return result, err
					}
					if condition.negative {
						matched = selectorNot(matched)
					}
					value = selectorAnd(value, matched)
				}
			}
			result.values[index] = selectorAnd(result.values[index], value)
		}
	}
	return result, nil
}

// Resolve is the sole native Selector interpreter. Tree order and
// ancestry are taken from the capture, never inferred from geometry or text.
type Tree struct {
	Tree          []contracts.UINode
	TreeComplete  *bool
	TreeStructure string
}

func Resolve(observation Tree, selector any) (Resolution, error) {
	resolution := Resolution{Nodes: []contracts.UINode{}, UnavailableReasons: []string{}}
	if observation.TreeStructure != "hierarchical" && observation.TreeStructure != "flat" {
		return resolution, errors.New("NATIVE_TREE_STRUCTURE_INVALID")
	}
	expression, err := (&parser{}).parse(selector, 1)
	if err != nil {
		return resolution, err
	}
	if expression.hierarchy && observation.TreeStructure != "hierarchical" {
		return resolution, ErrHierarchyUnavailable
	}
	const maxNodes = 10000
	capacity := min(len(observation.Tree), maxNodes)
	e := &evaluator{nodes: make([]*contracts.UINode, 0, capacity), reasons: map[string]bool{}}
	seen := make(map[string]bool, capacity)
	visits := 0
	var flatten func([]contracts.UINode, int, int) error
	flatten = func(nodes []contracts.UINode, parent, depth int) error {
		if depth > 64 {
			return errors.New("NATIVE_TREE_BUDGET")
		}
		for i := range nodes {
			node := &nodes[i]
			if len(e.nodes) >= maxNodes || node.NodeID == "" || seen[node.NodeID] {
				return errors.New("NATIVE_NODE_IDENTITY_INVALID")
			}
			if observation.TreeStructure == "flat" && len(node.Children) > 0 {
				return errors.New("NATIVE_FLAT_TREE_HAS_DESCENDANTS")
			}
			seen[node.NodeID] = true
			index := len(e.nodes)
			e.nodes = append(e.nodes, node)
			if expression.hierarchy {
				visits += depth + 1
				e.hierarchy = append(e.hierarchy, branch{parent: parent, depth: depth, visits: visits})
				if parent < 0 {
					e.roots = append(e.roots, index)
				} else {
					h := &e.hierarchy[parent]
					h.children = append(h.children, index)
				}
			}
			if err := flatten(node.Children, index, depth+1); err != nil {
				return err
			}
			if expression.hierarchy {
				e.hierarchy[index].end = len(e.nodes)
			}
		}
		return nil
	}
	if err = flatten(observation.Tree, -1, 0); err != nil {
		return resolution, err
	}
	e.all = make([]int, len(e.nodes))
	for i := range e.all {
		e.all[i] = i
	}
	set, err := e.evaluate(expression, e.all, observation.TreeComplete != nil && *observation.TreeComplete)
	if err != nil {
		return resolution, err
	}
	resolution.Complete = set.outside == selectorFalse
	for index, node := range e.nodes {
		if set.values[index] == selectorTrue {
			resolution.Nodes = append(resolution.Nodes, *node)
		}
		if set.values[index] == selectorUnknown {
			resolution.Complete = false
		}
	}
	if !resolution.Complete {
		for reason := range e.reasons {
			resolution.UnavailableReasons = append(resolution.UnavailableReasons, reason)
		}
		sort.Strings(resolution.UnavailableReasons)
	}
	return resolution, nil
}
