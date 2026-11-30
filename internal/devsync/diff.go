package devsync

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
)

// TableDiff summarizes how a table's DDL on target differs from source.
type TableDiff struct {
	// StructChanged means columns, persistence, partitioning or constraints differ and the table
	// must be dropped and recreated (Way 1).
	StructChanged bool
	StructReasons []string
	// DropIndexes are non-constraint index names on target that were removed or changed on source.
	DropIndexes []string
	// AddIndexes are non-constraint index names on source that are missing or changed on target.
	AddIndexes []string
	// DropTriggers are trigger names on target that were removed or changed on source.
	DropTriggers []string
	// AddTriggers are trigger names on source that are missing or changed on target.
	AddTriggers []string
}

// HasIndexOrTriggerChanges reports whether non-structural post-data objects differ.
func (d TableDiff) HasIndexOrTriggerChanges() bool {
	return len(d.DropIndexes) > 0 || len(d.AddIndexes) > 0 || len(d.DropTriggers) > 0 || len(d.AddTriggers) > 0
}

// Summary returns a compact one-line description of all DDL differences.
func (d TableDiff) Summary() string {
	var parts []string
	parts = append(parts, d.StructReasons...)
	if len(d.DropIndexes) > 0 {
		parts = append(parts, "drop indexes: "+strings.Join(d.DropIndexes, ", "))
	}
	if len(d.AddIndexes) > 0 {
		parts = append(parts, "add indexes: "+strings.Join(d.AddIndexes, ", "))
	}
	if len(d.DropTriggers) > 0 {
		parts = append(parts, "drop triggers: "+strings.Join(d.DropTriggers, ", "))
	}
	if len(d.AddTriggers) > 0 {
		parts = append(parts, "add triggers: "+strings.Join(d.AddTriggers, ", "))
	}
	return strings.Join(parts, "; ")
}

type columnSig struct {
	Name        string `json:"n"`
	TypeName    string `json:"t"`
	NotNull     bool   `json:"nn"`
	DefaultExpr string `json:"d"`
	Generated   byte   `json:"g"`
	Identity    byte   `json:"i"`
	Collation   string `json:"c"`
}

type tableStructSig struct {
	Kind        byte            `json:"k"`
	Persistence byte            `json:"p"`
	PartKey     string          `json:"pk"`
	PartBound   string          `json:"pb"`
	Columns     []columnSig     `json:"cols"`
	Constraints []ConstraintDef `json:"cons"`
}

// StructureHash returns a stable SHA-256 hex digest of the table's structural DDL (columns,
// persistence, partitioning and constraints).
func StructureHash(t TableDetail) string {
	sig := tableStructSig{
		Kind:        t.Table.Kind,
		Persistence: t.Table.Persistence,
		PartKey:     t.PartKey,
		PartBound:   t.PartBound,
		Columns:     make([]columnSig, len(t.Columns)),
		Constraints: slices.Clone(t.Constraints),
	}
	for i, c := range t.Columns {
		sig.Columns[i] = columnSig{
			Name:        c.Name,
			TypeName:    c.TypeName,
			NotNull:     c.NotNull,
			DefaultExpr: c.DefaultExpr,
			Generated:   c.Generated,
			Identity:    c.Identity,
			Collation:   c.Collation,
		}
	}
	slices.SortFunc(sig.Constraints, func(a, b ConstraintDef) int {
		if c := strings.Compare(a.Name, b.Name); c != 0 {
			return c
		}
		return strings.Compare(a.Def, b.Def)
	})
	raw, _ := json.Marshal(sig)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// DiffTable compares source and target TableDetail definitions. Structural or constraint changes
// require rebuilding the table; non-constraint index or trigger differences can be synced in place.
func DiffTable(src, dst TableDetail) TableDiff {
	var diff TableDiff
	addStruct := func(reason string) {
		diff.StructChanged = true
		diff.StructReasons = append(diff.StructReasons, reason)
	}

	if src.Table.Kind != dst.Table.Kind {
		addStruct(fmt.Sprintf("table kind changed (%c -> %c)", dst.Table.Kind, src.Table.Kind))
	}
	if src.Table.Persistence != dst.Table.Persistence {
		addStruct(fmt.Sprintf("persistence changed (%c -> %c)", dst.Table.Persistence, src.Table.Persistence))
	}
	if src.PartKey != dst.PartKey {
		addStruct("partition key changed")
	}
	if src.PartBound != dst.PartBound {
		addStruct("partition bound changed")
	}

	diffColumns(src.Columns, dst.Columns, addStruct)
	diffConstraints(src.Constraints, dst.Constraints, addStruct)

	diff.DropIndexes, diff.AddIndexes = diffNamedDefs(src.Indexes, dst.Indexes)
	diff.DropTriggers, diff.AddTriggers = diffNamedDefs(src.Triggers, dst.Triggers)
	return diff
}

func diffColumns(src, dst []ColumnDetail, add func(string)) {
	srcMap := make(map[string]ColumnDetail, len(src))
	for _, c := range src {
		srcMap[c.Name] = c
	}
	dstMap := make(map[string]ColumnDetail, len(dst))
	for _, c := range dst {
		dstMap[c.Name] = c
	}

	for _, c := range src {
		dc, ok := dstMap[c.Name]
		if !ok {
			add("column added: " + c.Name)
			continue
		}
		switch {
		case c.TypeName != dc.TypeName:
			add(fmt.Sprintf("column type changed: %s (%s -> %s)", c.Name, dc.TypeName, c.TypeName))
		case c.NotNull != dc.NotNull:
			add(fmt.Sprintf("column nullability changed: %s", c.Name))
		case c.DefaultExpr != dc.DefaultExpr:
			add(fmt.Sprintf("column default changed: %s", c.Name))
		case c.Generated != dc.Generated:
			add(fmt.Sprintf("column generated changed: %s", c.Name))
		case c.Identity != dc.Identity:
			add(fmt.Sprintf("column identity changed: %s", c.Name))
		case c.Collation != dc.Collation:
			add(fmt.Sprintf("column collation changed: %s", c.Name))
		}
	}
	for _, c := range dst {
		if _, ok := srcMap[c.Name]; !ok {
			add("column removed: " + c.Name)
		}
	}
	// Column order matters for SELECT * and COPY defaults.
	if len(src) == len(dst) {
		sameNames := true
		orderChanged := false
		for i := range src {
			if _, ok := dstMap[src[i].Name]; !ok {
				sameNames = false
				break
			}
			if src[i].Name != dst[i].Name {
				orderChanged = true
			}
		}
		if sameNames && orderChanged {
			add("column order changed")
		}
	}
}

func diffConstraints(src, dst []ConstraintDef, add func(string)) {
	srcMap := make(map[string]ConstraintDef, len(src))
	for _, c := range src {
		srcMap[c.Name] = c
	}
	dstMap := make(map[string]ConstraintDef, len(dst))
	for _, c := range dst {
		dstMap[c.Name] = c
	}
	for _, c := range src {
		dc, ok := dstMap[c.Name]
		if !ok {
			add("constraint added: " + c.Name)
		} else if c.Type != dc.Type || c.Def != dc.Def {
			add("constraint changed: " + c.Name)
		}
	}
	for _, c := range dst {
		if _, ok := srcMap[c.Name]; !ok {
			add("constraint removed: " + c.Name)
		}
	}
}

func diffNamedDefs(src, dst map[string]string) (drop, add []string) {
	for name, ddef := range dst {
		sdef, ok := src[name]
		if !ok || normalizeDef(sdef) != normalizeDef(ddef) {
			drop = append(drop, name)
		}
	}
	for name, sdef := range src {
		ddef, ok := dst[name]
		if !ok || normalizeDef(sdef) != normalizeDef(ddef) {
			add = append(add, name)
		}
	}
	slices.Sort(drop)
	slices.Sort(add)
	return drop, add
}

func normalizeDef(s string) string {
	return strings.TrimSpace(s)
}

// EnumAddition is one missing enum value to add with ALTER TYPE ... ADD VALUE IF NOT EXISTS.
type EnumAddition struct {
	Schema string
	Type   string
	Value  string
	Before string // optional existing value to insert before, preserving source enum sort order
}

// NonTableDiff summarizes non-table DDL adjustments needed on an existing target database.
type NonTableDiff struct {
	MissingSchemas []string
	EnumAdditions  []EnumAddition
	DropViews      []QualifiedName
	DropMatViews   []QualifiedName
	DropRoutines   []RoutineSig
}

// DiffNonTable compares non-table objects between source and target.
func DiffNonTable(src, dst *NonTableObjects) NonTableDiff {
	var diff NonTableDiff
	if src == nil || dst == nil {
		return diff
	}

	dstSchemas := make(map[string]bool, len(dst.Schemas))
	for _, s := range dst.Schemas {
		dstSchemas[s] = true
	}
	for _, s := range src.Schemas {
		if !dstSchemas[s] {
			diff.MissingSchemas = append(diff.MissingSchemas, s)
		}
	}

	// Enums existing on both source and target: detect newly added values.
	enumKeys := make([]string, 0, len(src.Enums))
	for k := range src.Enums {
		enumKeys = append(enumKeys, k)
	}
	slices.Sort(enumKeys)
	for _, k := range enumKeys {
		dstLabels, ok := dst.Enums[k]
		if !ok {
			continue // whole enum is missing; pg_restore pre-data will create it
		}
		sch, typ, _ := strings.Cut(k, ".")
		dstSet := make(map[string]bool, len(dstLabels))
		for _, v := range dstLabels {
			dstSet[v] = true
		}
		srcLabels := src.Enums[k]
		for i, v := range srcLabels {
			if dstSet[v] {
				continue
			}
			// Find the next label that already exists on target so we preserve sort order.
			before := ""
			for j := i + 1; j < len(srcLabels); j++ {
				if dstSet[srcLabels[j]] {
					before = srcLabels[j]
					break
				}
			}
			diff.EnumAdditions = append(diff.EnumAdditions, EnumAddition{
				Schema: sch, Type: typ, Value: v, Before: before,
			})
			dstSet[v] = true
		}
	}

	// Views whose definition changed on source.
	for k, sdef := range src.Views {
		if ddef, ok := dst.Views[k]; ok && normalizeDef(sdef) != normalizeDef(ddef) {
			sch, name, _ := strings.Cut(k, ".")
			diff.DropViews = append(diff.DropViews, QualifiedName{Schema: sch, Name: name})
		}
	}
	slices.SortFunc(diff.DropViews, func(a, b QualifiedName) int { return strings.Compare(a.FullName(), b.FullName()) })

	// Materialized views whose definition changed on source.
	for k, sdef := range src.MatViews {
		if ddef, ok := dst.MatViews[k]; ok && normalizeDef(sdef) != normalizeDef(ddef) {
			sch, name, _ := strings.Cut(k, ".")
			diff.DropMatViews = append(diff.DropMatViews, QualifiedName{Schema: sch, Name: name})
		}
	}
	slices.SortFunc(diff.DropMatViews, func(a, b QualifiedName) int { return strings.Compare(a.FullName(), b.FullName()) })

	// Functions/procedures whose definition changed on source.
	for k, sr := range src.Routines {
		if dr, ok := dst.Routines[k]; ok && normalizeDef(sr.Def) != normalizeDef(dr.Def) {
			diff.DropRoutines = append(diff.DropRoutines, dr)
		}
	}
	slices.SortFunc(diff.DropRoutines, func(a, b RoutineSig) int { return strings.Compare(a.Key(), b.Key()) })

	return diff
}
