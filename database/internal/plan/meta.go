package plan

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"reflect"
	"sync"
	"time"

	"github.com/go-origo/origo/internal/channel"
	"github.com/go-origo/origo/internal/dbmeta"
)

// Desc is the descriptor of a struct type: its columns as a raw destination
// and, for a model, its validated key, table and relationships.
type Desc struct {
	*dbmeta.Model
	Type reflect.Type
	// Scalar is set for a destination scanned from one column.
	Scalar bool
	// encrypted is set for a Scalar that is a hash.Encrypted.
	encrypted bool
	// targets maps each relationship target key to its type.
	targets map[string]reflect.Type
}

// Model is a model registration request for db.Config.Models.
type Model struct{ t reflect.Type }

// NewModel returns the registration request for t.
func NewModel(t reflect.Type) Model { return Model{t} }

// Type returns the registered type.
func (m Model) Type() reflect.Type { return m.t }

type entry struct {
	rawOnce   sync.Once
	raw       *Desc
	rawErr    error
	modelOnce sync.Once
	model     *Desc
	modelErr  error
}

// cache holds the descriptors of named types, which a program has a bounded
// number of. Unnamed types, which reflect.StructOf can make without bound, are
// compiled per use instead.
var cache sync.Map // reflect.Type → *entry

func entryFor(t reflect.Type) *entry {
	if t.Name() == "" {
		return &entry{}
	}
	if e, ok := cache.Load(t); ok {
		return e.(*entry)
	}
	e, _ := cache.LoadOrStore(t, &entry{})
	return e.(*entry)
}

// DeletedAt marks a soft-deleted record; model.DeletedAt aliases it. A
// model with one has its deletes set it and its queries skip set rows.
type DeletedAt struct{ sql.NullTime }

var (
	deletedAtT = reflect.TypeFor[DeletedAt]()
	ctxErrFn   = reflect.TypeFor[func(context.Context) error]()
	scannerT   = reflect.TypeFor[sql.Scanner]()
	valuerT    = reflect.TypeFor[driver.Valuer]()
	timeT      = reflect.TypeFor[time.Time]()
	bytesT     = reflect.TypeFor[[]byte]()
	rawBytesT  = reflect.TypeFor[sql.RawBytes]()
)

// IsScalar reports whether values of t bind or scan as one column.
func IsScalar(t reflect.Type) bool {
	if t == rawBytesT {
		return false
	}
	if t == timeT || t == bytesT || t.Implements(valuerT) || reflect.PointerTo(t).Implements(scannerT) {
		return true
	}
	switch t.Kind() {
	case reflect.Bool, reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64,
		reflect.Float32, reflect.Float64, reflect.String:
		return true
	}
	return false
}

// Describe returns the descriptor of t as a destination of raw rows.
func Describe(t reflect.Type) (*Desc, error) {
	e := entryFor(t)
	e.rawOnce.Do(func() { e.raw, e.rawErr = compile(t) })
	return e.raw, e.rawErr
}

// DescribeModel returns the descriptor of model type T: Describe plus a key, a
// valid table and relationships checked against the related types.
func DescribeModel(t reflect.Type) (*Desc, error) {
	e := entryFor(t)
	e.modelOnce.Do(func() { e.model, e.modelErr = compileModel(t) })
	return e.model, e.modelErr
}

func modelErr(t reflect.Type, errs []error) error {
	return &Error{Kind: ErrInvalidModel, Model: t.String(), Detail: errors.Join(errs...).Error()}
}

// isEncrypted reports whether t is a hash.Encrypted or a pointer to one.
func isEncrypted(t reflect.Type) bool {
	return channel.IsEncrypted(t) || t.Kind() == reflect.Pointer && channel.IsEncrypted(t.Elem())
}

func compile(t reflect.Type) (*Desc, error) {
	if IsScalar(t) || t.Kind() == reflect.Pointer && IsScalar(t.Elem()) {
		return &Desc{Type: t, Scalar: true, encrypted: isEncrypted(t)}, nil
	}
	if t.Kind() != reflect.Struct {
		return nil, &Error{Kind: ErrInvalidModel, Model: t.String(), Detail: "a destination must be a struct or a scalar type"}
	}
	targets := map[string]reflect.Type{}
	s, err := structOf(t, targets)
	if err != nil {
		return nil, modelErr(t, []error{err})
	}
	m, errs := dbmeta.Compile(s)
	if len(errs) > 0 {
		return nil, modelErr(t, errs)
	}
	return &Desc{Model: m, Type: t, targets: targets}, nil
}

func compileModel(t reflect.Type) (*Desc, error) {
	if t.Kind() != reflect.Struct || IsScalar(t) {
		return nil, &Error{Kind: ErrInvalidModel, Model: t.String(), Detail: "a model must be a named struct type, not a pointer"}
	}
	raw, err := Describe(t)
	if err != nil {
		return nil, err
	}
	m := *raw.Model
	m.Edges = append([]dbmeta.Edge(nil), m.Edges...)
	errs := m.CheckModel()
	errs = append(errs, m.BindEdges(func(key string) (*dbmeta.Model, error) {
		peer, err := Describe(raw.targets[key])
		if err != nil {
			return nil, err
		}
		return peer.Model, nil
	})...)
	if len(errs) > 0 {
		return nil, modelErr(t, errs)
	}
	return &Desc{Model: &m, Type: t, targets: raw.targets}, nil
}

// HasTableName reports whether the descriptor has a table.
func (d *Desc) HasTableName() bool { return d.Table != "" }

type tableNamer interface{ TableName() string }

func structOf(t reflect.Type, targets map[string]reflect.Type) (s *dbmeta.Struct, err error) {
	s = &dbmeta.Struct{Name: t.Name(), Key: key(t)}
	pt := reflect.PointerTo(t)
	for _, h := range dbmeta.Hooks {
		if m, ok := pt.MethodByName(h); ok {
			if s.Methods == nil {
				s.Methods = map[string]bool{}
			}
			// m.Type has the receiver first; compare the method value's type.
			s.Methods[h] = m.Type.NumIn() == 2 && m.Type.NumOut() == 1 &&
				m.Type.In(1) == ctxErrFn.In(0) && m.Type.Out(0) == ctxErrFn.Out(0)
		}
	}
	if tn, ok := reflect.Zero(t).Interface().(tableNamer); ok {
		func() {
			defer func() {
				if p := recover(); p != nil {
					err = fmt.Errorf("TableName panicked")
				}
			}()
			s.Table, s.HasTable = tn.TableName(), true
		}()
		if err != nil {
			return nil, err
		}
	}
	for i := range t.NumField() {
		sf := t.Field(i)
		f := dbmeta.Field{Name: sf.Name, Index: i, Exported: sf.IsExported(), Anonymous: sf.Anonymous}
		f.DB, f.HasDB = sf.Tag.Lookup("db")
		f.Model, f.HasModel = sf.Tag.Lookup("model")
		ft := sf.Type
		switch {
		case IsScalar(ft):
			f.Kind = dbmeta.Scalar
		case ft.Kind() == reflect.Pointer && IsScalar(ft.Elem()):
			f.Kind, f.Nullable = dbmeta.Scalar, true
			ft = ft.Elem()
		case ft.Kind() == reflect.Struct:
			f.Kind = dbmeta.StructValue
			if f.Exported && (!f.HasDB || f.DB != "-") {
				if f.Elem, err = structOf(ft, targets); err != nil {
					return nil, err
				}
			}
		case ft.Kind() == reflect.Pointer && ft.Elem().Kind() == reflect.Struct:
			f.Kind = dbmeta.StructPtr
		case ft.Kind() == reflect.Slice && ft.Elem().Kind() == reflect.Struct:
			f.Kind = dbmeta.StructSlice
		default:
			f.Kind = dbmeta.Other
		}
		if f.Kind == dbmeta.StructPtr || f.Kind == dbmeta.StructSlice {
			target := ft.Elem()
			f.Target, f.TargetName = key(target), target.Name()
			targets[f.Target] = target
		}
		f.Type = ft.String()
		f.Time = ft == timeT
		f.SoftDelete = ft == deletedAtT
		f.Encrypted = channel.IsEncrypted(ft)
		switch ft.Kind() {
		case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
			f.SignedInt = f.Kind == dbmeta.Scalar
		}
		s.Fields = append(s.Fields, f)
	}
	return s, nil
}

func key(t reflect.Type) string { return t.PkgPath() + "." + t.String() }
