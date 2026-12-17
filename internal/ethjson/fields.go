// Package ethjson decodes geth wire types with streaming JSON v2 validation.
package ethjson

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"maps"
	"strings"
	"sync"
)

// objectFields records required (true) and optional or observed (false) fields.
// A decoder owns its copy for one operation. jsontext checks duplicate names.
type objectFields map[string]bool

// Unknown values are validated and skipped without retaining their JSON bodies.
type discardedField struct{}

func (fields objectFields) unmarshalers() *json.Unmarshalers {
	return json.UnmarshalFromFunc(func(d *jsontext.Decoder, value any) error {
		depth := d.StackDepth()
		if depth == 0 && d.PeekKind() != jsontext.KindBeginObject {
			return errors.New("expected JSON object")
		}
		if depth == 1 {
			name := d.StackPointer().LastToken()
			if fields[name] {
				if d.PeekKind() == jsontext.KindNull {
					return fmt.Errorf("null field %s", name)
				}
				fields[name] = false
			}
			if _, unknown := value.(*discardedField); unknown {
				for canonical := range fields {
					if strings.EqualFold(name, canonical) {
						return fmt.Errorf("non-canonical field %q; expected %q", name, canonical)
					}
				}
				return d.SkipValue()
			}
		}
		return errors.ErrUnsupported
	})
}

func (fields objectFields) check() error {
	for name, missing := range fields {
		if missing {
			return fmt.Errorf("missing field %s", name)
		}
	}
	return nil
}

// objectDecoder builds one pool per schema and quantity format. Each option
// captures its own mutable field table, reset even after a partial decode.
func objectDecoder(names objectFields, extra *json.Unmarshalers) func(io.Reader, any) error {
	type decoder struct {
		fields  objectFields
		options json.Options
	}
	pool := sync.Pool{New: func() any {
		fields := make(objectFields, len(names))
		opts := json.WithUnmarshalers(json.JoinUnmarshalers(fields.unmarshalers(), extra, hexUnmarshalers))
		return &decoder{fields, opts}
	}}
	return func(r io.Reader, dst any) error {
		d := pool.Get().(*decoder)
		defer pool.Put(d)
		maps.Copy(d.fields, names)
		if err := json.UnmarshalRead(r, dst, d.options); err != nil {
			return err
		}
		return d.fields.check()
	}
}
