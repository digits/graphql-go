package packer

import "fmt"

// Binding follows a resolver's compiled argument packers during variable
// validation. Its zero value denotes an input with no resolver decoder.
type Binding struct {
	p      packer
	field  *structPackerField
	parent *Binding
}

func (p *StructPacker) Binding() Binding {
	if p == nil {
		return Binding{}
	}
	return Binding{p: p}
}

func (b Binding) Field(name string) Binding {
	if p, ok := b.p.(*StructPacker); ok {
		for _, f := range p.fields {
			if f.name == name {
				return Binding{p: nonNullPacker(f.packer), field: f, parent: &b}
			}
		}
	}
	return Binding{}
}

func (b Binding) Element() Binding {
	if p, ok := b.p.(*listPacker); ok {
		b.p = nonNullPacker(p.elem)
		return b
	}
	return Binding{}
}

func nonNullPacker(p packer) packer {
	if n, ok := p.(*nullPacker); ok {
		return n.elemPacker
	}
	return p
}

func (b Binding) SamePacker(other Binding) bool { return b.p == other.p }

func (b Binding) HasScalarDecoder() bool {
	_, ok := b.p.(*unmarshalerPacker)
	return ok
}

func (b Binding) DecodeScalar(value any) (custom bool, err error) {
	p, ok := b.p.(*unmarshalerPacker)
	if !ok {
		return false, nil
	}
	_, err = p.Pack(value)
	if err != nil {
		for b.field != nil {
			err = fmt.Errorf("%q of type %q: %w", b.field.name, b.field.typ, err)
			b = *b.parent
		}
	}
	return true, err
}

// ObjectField also handles a single object literal coerced to a list.
func (b Binding) ObjectField(name string) Binding {
	for {
		if _, ok := b.p.(*listPacker); !ok {
			return b.Field(name)
		}
		b = b.Element()
	}
}
