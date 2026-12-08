package mcp

import (
	"encoding/json"
	"fmt"
	"maps"
	"reflect"
	"strconv"
	"strings"

	toongo "github.com/toon-format/toon-go"
)

// The storage models keep these JSON columns as strings for the database and
// HTTP APIs. Decode only the explicitly declared columns of an MCP result.
type telemetryResult struct {
	schema   reflect.Type
	rowKey   string
	columns  []string
	children []string
	resource bool
}

type resourceReference struct {
	id    string
	value map[string]any
}

func (spec telemetryResult) encode(out any) ([]byte, any, error) {
	model, err := jsonModel(out)
	if err != nil {
		return nil, nil, err
	}
	page := model.(map[string]any)
	rows, _ := page[spec.rowKey].([]any)
	if rows == nil {
		rows = []any{}
		page[spec.rowKey] = rows
	}
	var references map[string]resourceReference
	var byJSON map[string]resourceReference
	var ids []string
	repeated := false
	for i, item := range rows {
		row := item.(map[string]any)
		if err := decodeTelemetryColumns(row, spec.columns); err != nil {
			return nil, nil, fmt.Errorf("%s row %d: %w", spec.rowKey, i+1, err)
		}
		for _, key := range spec.children {
			children, _ := row[key].([]any)
			for j, child := range children {
				if child, ok := child.(map[string]any); ok {
					if err := decodeTelemetryColumns(child, []string{"attributes"}); err != nil {
						return nil, nil, fmt.Errorf("%s row %d %s item %d: %w", spec.rowKey, i+1, key, j+1, err)
					}
				}
			}
		}
		raw, ok := row["resource"].(string)
		if !spec.resource || !ok {
			continue
		}
		if ref, ok := byJSON[raw]; ok {
			row["resource"], ids[i], repeated = ref.value, ref.id, true
			continue
		}
		if err := decodeTelemetryColumns(row, []string{"resource"}); err != nil {
			return nil, nil, fmt.Errorf("%s row %d: %w", spec.rowKey, i+1, err)
		}
		object, ok := row["resource"].(map[string]any)
		if !ok {
			continue
		}
		// encoding/json sorts map keys recursively. Build this identity before
		// converting large integers to strings for MCP clients.
		canonical, err := json.Marshal(object)
		if err != nil {
			return nil, nil, err
		}
		if references == nil {
			references = make(map[string]resourceReference)
			byJSON = make(map[string]resourceReference)
			ids = make([]string, len(rows))
		}
		ref, found := references[string(canonical)]
		if found {
			repeated = true
		} else {
			ref = resourceReference{id: fmt.Sprintf("r%d", len(references)), value: object}
			references[string(canonical)] = ref
		}
		byJSON[raw] = ref
		row["resource"], ids[i] = ref.value, ref.id
	}

	preserveLargeIntegers(page)
	inline, err := toongo.Marshal(page)
	if err != nil || !repeated {
		return inline, page, err
	}
	dictionary := make(map[string]any, len(references))
	for _, ref := range references {
		dictionary[ref.id] = ref.value
	}
	compacted := maps.Clone(page)
	compactedRows := make([]any, len(rows))
	for i, id := range ids {
		compactedRows[i] = rows[i]
		if id != "" {
			row := maps.Clone(rows[i].(map[string]any))
			delete(row, "resource")
			row["resource_id"] = id
			compactedRows[i] = row
		}
	}
	compacted[spec.rowKey], compacted["resources"] = compactedRows, dictionary
	encoded, err := toongo.Marshal(compacted)
	if err != nil {
		return nil, nil, err
	}
	if len(encoded) < len(inline) {
		return encoded, compacted, nil
	}
	return inline, page, nil
}

func decodeTelemetryColumns(row map[string]any, columns []string) error {
	for _, column := range columns {
		raw, ok := row[column].(string)
		if !ok {
			continue
		}
		if raw == "" {
			// The string-backed storage models also scan SQL NULL as "".
			row[column] = nil
			continue
		}
		decoder := json.NewDecoder(strings.NewReader(raw))
		decoder.UseNumber()
		var value any
		if err := decoder.Decode(&value); err != nil || strings.Trim(raw[decoder.InputOffset():], " \t\r\n") != "" {
			return fmt.Errorf("invalid JSON in %s", column)
		}
		row[column] = normalizeTelemetryNumbers(value)
	}
	return nil
}

// Normalize equivalent JSON decimal spellings before resource comparison and
// before the safe-integer check. Work on the digits so a 64-bit integer in
// exponent notation does not pass through float64.
func normalizeTelemetryNumbers(value any) any {
	switch v := value.(type) {
	case map[string]any:
		for key, child := range v {
			v[key] = normalizeTelemetryNumbers(child)
		}
	case []any:
		for i, child := range v {
			v[i] = normalizeTelemetryNumbers(child)
		}
	case json.Number:
		mantissa, exponent := string(v), int64(0)
		if !strings.ContainsAny(mantissa, ".eE") && mantissa != "-0" {
			return v
		}
		if i := strings.IndexAny(mantissa, "eE"); i >= 0 {
			var err error
			exponent, err = strconv.ParseInt(mantissa[i+1:], 10, 32)
			if err != nil {
				return v
			}
			mantissa = mantissa[:i]
		}
		negative := strings.HasPrefix(mantissa, "-")
		whole, fraction, _ := strings.Cut(strings.TrimPrefix(mantissa, "-"), ".")
		digits := strings.TrimLeft(whole+fraction, "0")
		if digits == "" {
			return json.Number("0")
		}
		significant := strings.TrimRight(digits, "0")
		exponent += int64(len(digits) - len(significant) - len(fraction))
		if exponent >= 0 && int64(len(significant))+exponent <= 308 {
			significant += strings.Repeat("0", int(exponent))
		} else {
			significant += "e" + strconv.FormatInt(exponent, 10)
		}
		if negative {
			significant = "-" + significant
		}
		return json.Number(significant)
	}
	return value
}
