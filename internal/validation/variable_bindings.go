package validation

import (
	"errors"
	"slices"

	"github.com/graph-gophers/graphql-go/ast"
	gqlerrors "github.com/graph-gophers/graphql-go/errors"
	"github.com/graph-gophers/graphql-go/internal/exec/packer"
	"github.com/graph-gophers/graphql-go/internal/exec/resolvable"
	"github.com/graph-gophers/graphql-go/internal/query"
)

// ValidateResolved uses the resolver graph attached to this schema instance.
func ValidateResolved(s *resolvable.Schema, doc *ast.ExecutableDefinition, variables map[string]any, maxDepth, overlapPairLimit int, validateDeprecated bool, operationName string) []*gqlerrors.QueryError {
	// Wrap supplied, declared variables for validation only. Execution packs
	// the caller's original values. Omitted variables keep their defaults.
	if len(variables) != 0 {
		lookup := &variableBindingLookup{schema: s}
		scoped := make(map[string]any)
		for _, op := range doc.Operations {
			if operationName != "" && op.Name.Name != operationName {
				continue
			}
			for _, v := range op.Vars {
				name := v.Name.Name
				if value, supplied := variables[name]; supplied {
					scoped[name] = resolverVariable{value, lookup}
				}
			}
		}
		variables = scoped
	}
	return ValidateForOperation(&s.Schema, doc, variables, maxDepth, overlapPairLimit, validateDeprecated, operationName)
}

type resolverVariable struct {
	value  any
	lookup *variableBindingLookup
}

// Intercept only values supplied by ValidateResolved, where the resolver
// binding is known. Both paths use the same structural validator.
func resolveRuntimeInput(c *opContext, v *ast.InputValueDefinition, val any, t ast.Type, at string) (value any, effectiveType ast.Type, handled bool) {
	if bound, ok := val.(resolverVariable); ok {
		val = bound.value
		if val != nil {
			t = bindInput(t, bound.lookup.variable(c, v))
		}
	}
	input, ok := t.(*resolverInput)
	if !ok {
		return val, t, false
	}
	if val == nil {
		return val, input.Type, false
	}
	if scalar, ok := input.Type.(*ast.ScalarTypeDefinition); ok {
		input.uses.validateScalar(c, v, scalar, val, at)
		return val, t, true
	}
	return val, input.objectType(), false
}

// Only the current operation is retained. Lookup happens after depth and
// operation-name checks, the first time that operation validates a supplied value.
type variableBindingLookup struct {
	schema *resolvable.Schema
	op     *ast.OperationDefinition
	uses   map[string]bindings
}

func (l *variableBindingLookup) variable(c *opContext, v *ast.InputValueDefinition) bindings {
	op := c.ops[0]
	if l.op != op {
		l.uses = variableBindings(l.schema, c.doc, op)
		l.op = op
	}
	return l.uses[v.Name.Name]
}

// A request-local view of an input type. The schema shared by clones stays
// immutable. Upstream validates the ordinary GraphQL types and wrappers.
type resolverInput struct {
	ast.Type
	uses   bindings
	object *ast.InputObject
}

func bindInput(t ast.Type, uses bindings) ast.Type {
	switch def := t.(type) {
	case *ast.NonNull:
		if child := bindInput(def.OfType, uses); child != def.OfType {
			return &ast.NonNull{OfType: child}
		}
	case *ast.List:
		if child := bindInput(def.OfType, uses.elements()); child != def.OfType {
			return &ast.List{OfType: child}
		}
	case *ast.InputObject:
		if len(uses) != 0 {
			return &resolverInput{Type: t, uses: uses}
		}
	case *ast.ScalarTypeDefinition:
		for _, b := range uses {
			if b.HasScalarDecoder() {
				return &resolverInput{Type: t, uses: uses}
			}
		}
	}
	return t
}

func (r *resolverInput) objectType() *ast.InputObject {
	// Bind one level on demand so recursive inputs terminate and list elements
	// reuse the same view. Copy only fields whose type has a resolver binding.
	if r.object == nil {
		obj := *r.Type.(*ast.InputObject)
		obj.Values = slices.Clone(obj.Values)
		for i, f := range obj.Values {
			if t := bindInput(f.Type, r.uses.field(f.Name.Name)); t != f.Type {
				field := *f
				field.Type = t
				obj.Values[i] = &field
			}
		}
		r.object = &obj
	}
	return r.object
}

type bindings []packer.Binding

func (bs bindings) add(b packer.Binding) bindings {
	for _, existing := range bs {
		if existing.SamePacker(b) {
			return bs
		}
	}
	return append(bs, b)
}

func (bs bindings) field(name string) bindings {
	var out bindings
	for _, b := range bs {
		out = out.add(b.Field(name))
	}
	return out
}

func (bs bindings) elements() bindings {
	var out bindings
	for _, b := range bs {
		out = out.add(b.Element())
	}
	return out
}

type extendedError interface {
	error
	Extensions() map[string]any
}

func (bs bindings) validateScalar(c *opContext, v *ast.InputValueDefinition, t *ast.ScalarTypeDefinition, val any, at string) {
	builtin := validScalarVariable(t.Name, val)
	for _, b := range bs {
		custom, err := b.DecodeScalar(val)
		if err == nil && (custom || builtin) {
			continue
		}

		// Preserve the existing type errors for invalid built-in values and
		// the packer's error context and extensions for decoder failures.
		if builtin {
			c.addVariableErr(v.Loc, "%s", err)
		} else {
			c.addVariableErr(v.Loc, "Variable \"%s\" has invalid value%s.\nExpected type \"%s\", found %T.", v.Name.Name, at, t, val)
		}
		if ex, ok := errors.AsType[extendedError](err); ok && !c.variableErrorLimitHit {
			c.errs[len(c.errs)-1].Extensions = ex.Extensions()
		}
		return
	}
}

// One document can use a variable at several differently bound inputs. Walk
// the operation's resolver graph without evaluating directives or resolvers.
type bindingCollector struct {
	schema  *resolvable.Schema
	doc     *ast.ExecutableDefinition
	uses    map[string]bindings
	visited map[fragmentBinding]bool
}

type fragmentBinding struct {
	fragment *ast.Fragment
	obj      *resolvable.Object
}

func variableBindings(s *resolvable.Schema, doc *ast.ExecutableDefinition, op *ast.OperationDefinition) map[string]bindings {
	var root resolvable.Resolvable
	switch op.Type {
	case query.Query:
		root = s.Query
	case query.Mutation:
		root = s.Mutation
	case query.Subscription:
		root = s.Subscription
	}
	if root == nil {
		return nil
	}
	c := bindingCollector{schema: s, doc: doc, uses: make(map[string]bindings), visited: make(map[fragmentBinding]bool)}
	c.directives(op.Directives)
	for _, v := range op.Vars {
		c.directives(v.Directives)
	}
	c.selections(root, op.Selections)
	return c.uses
}

func (c *bindingCollector) directives(ds ast.DirectiveList) {
	for _, d := range ds {
		c.arguments(d.Arguments, nil)
	}
}

func (c *bindingCollector) arguments(args ast.ArgumentList, p *packer.StructPacker) {
	for _, a := range args {
		c.value(a.Value, p.Binding().Field(a.Name.Name))
	}
}

func (c *bindingCollector) value(v ast.Value, b packer.Binding) {
	switch v := v.(type) {
	case *ast.Variable:
		c.uses[v.Name] = c.uses[v.Name].add(b)
	case *ast.ObjectValue:
		for _, f := range v.Fields {
			c.value(f.Value, b.ObjectField(f.Name.Name))
		}
	case *ast.ListValue:
		for _, elem := range v.Values {
			c.value(elem, b.Element())
		}
	}
}

func (c *bindingCollector) selections(r resolvable.Resolvable, sels ast.SelectionSet) {
	if len(sels) == 0 {
		return
	}
	if l, ok := r.(*resolvable.List); ok {
		c.selections(l.Elem, sels)
		return
	}
	obj, _ := r.(*resolvable.Object)
	for _, sel := range sels {
		switch sel := sel.(type) {
		case *ast.Field:
			c.directives(sel.Directives)
			var field *resolvable.Field
			if obj != nil {
				field = obj.Fields[sel.Name.Name]
			}
			if field == nil {
				c.arguments(sel.Arguments, nil)
				c.selections(nil, sel.SelectionSet)
				continue
			}
			if field.ArgsPacker != nil || len(field.Implementations) == 0 {
				c.arguments(sel.Arguments, field.ArgsPacker)
			}
			for _, impl := range field.Implementations {
				c.arguments(sel.Arguments, impl.Field.ArgsPacker)
			}
			c.selections(field.ValueExec, sel.SelectionSet)
		case *ast.InlineFragment:
			c.directives(sel.Directives)
			c.fragment(obj, &sel.Fragment)
		case *ast.FragmentSpread:
			c.directives(sel.Directives)
			if f := c.doc.Fragments.Get(sel.Name.Name); f != nil {
				c.directives(f.Directives)
				c.fragment(obj, &f.Fragment)
			}
		}
	}
}

func (c *bindingCollector) fragment(obj *resolvable.Object, f *ast.Fragment) {
	key := fragmentBinding{f, obj}
	if c.visited[key] {
		return
	}
	c.visited[key] = true
	if obj == nil {
		c.selections(nil, f.Selections)
		return
	}
	on := f.On.Name
	_, implements := obj.Interfaces[on]
	if on == "" || on == obj.Name || implements {
		c.selections(obj, f.Selections)
	} else if a := obj.TypeAssertions[on]; a != nil {
		c.selections(a.TypeExec, f.Selections)
	} else if iface, ok := c.schema.Types[on].(*ast.InterfaceTypeDefinition); ok {
		for _, t := range iface.PossibleTypes {
			if a := obj.TypeAssertions[t.Name]; a != nil {
				c.selections(a.TypeExec, f.Selections)
			}
		}
	}
}
