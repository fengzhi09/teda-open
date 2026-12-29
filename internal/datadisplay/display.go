package datadisplay

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/google/jsonschema-go/jsonschema"
)

const (
	Version        = 1
	MaxBytes       = 32 * 1024
	MaxRows        = 100
	maxColumns     = 12
	maxNumber      = 9007199254740991
	SourceInline   = "inline"
	SourceProgress = "project_progress"
	SourceCatalog  = "resource_catalog"
)

var (
	// ErrInvalid marks input that does not match the display protocol.
	ErrInvalid = errors.New("展示声明格式无效")
	// ErrUnavailable marks an unavailable source or an invalid dataset from that source.
	ErrUnavailable = errors.New("展示数据当前不可用")
)

// Column describes the meaning and type of a table column.
type Column struct {
	Label       string `json:"label"`
	Type        string `json:"type"`
	Unit        string `json:"unit,omitempty"`
	Description string `json:"description,omitempty"`
}

// Dataset contains display values and the data's description.
type Dataset struct {
	Title       string   `json:"title"`
	Summary     string   `json:"summary,omitempty"`
	SourceLabel string   `json:"source_label,omitempty"`
	AsOf        string   `json:"as_of,omitempty"`
	Columns     []Column `json:"columns"`
	Rows        [][]any  `json:"rows"`
}

// Result is the data object bound to the surface root.
type Result struct {
	Version  int      `json:"version"`
	Template string   `json:"template"`
	Source   string   `json:"source"`
	Data     *Dataset `json:"data"`
}

// Display is the fixed layout and per-request data read through MCP.
type Display struct {
	TemplateURI    string
	TemplateSHA256 string
	Text           string
	Messages       []json.RawMessage
}

// Query validates the declaration and calls load only for the given dynamic source.
func Query(ctx context.Context, raw json.RawMessage, dynamicSource string, load func(context.Context) (*Dataset, error)) (*Result, error) {
	schema := querySchema(dynamicSource, false)
	var request Result
	if err := decode(raw, schema, &request); err != nil {
		return nil, err
	}
	if request.Source == SourceInline {
		if err := validateRows(request.Template, request.Data); err != nil {
			return nil, err
		}
		return &request, nil
	}
	if load == nil {
		return nil, ErrUnavailable
	}
	data, err := load(ctx)
	if err != nil {
		return nil, err
	}
	rawData, err := json.Marshal(data)
	if err != nil {
		return nil, ErrUnavailable
	}
	var normalized Dataset
	if err := decode(rawData, datasetSchema(), &normalized); err != nil {
		return nil, ErrUnavailable
	}
	if err := validateRows(request.Template, &normalized); err != nil {
		return nil, ErrUnavailable
	}
	request.Data = &normalized
	return &request, nil
}

func validateRows(template string, data *Dataset) error {
	if template != "table" && (len(data.Columns) != 2 || data.Columns[0].Type != "text" || data.Columns[1].Type != "number") {
		return invalid("图表需要两列，依次为 text 和 number。")
	}
	labels := make(map[string]bool, len(data.Columns))
	for _, column := range data.Columns {
		label := strings.TrimSpace(column.Label)
		if label == "" || labels[label] {
			return invalid("列名须非空且唯一。")
		}
		labels[label] = true
	}
	if strings.TrimSpace(data.Title) == "" {
		return invalid("title 须填写标题。")
	}
	for _, row := range data.Rows {
		if len(row) != len(data.Columns) {
			return invalid("每行须与列数相同。")
		}
		for i, cell := range row {
			switch cell.(type) {
			case nil:
			case string:
				if data.Columns[i].Type != "text" {
					return invalid("number 列只接受数值或 null。")
				}
			case json.Number:
				if data.Columns[i].Type != "number" {
					return invalid("text 列只接受字符串或 null。")
				}
			}
		}
	}
	return nil
}

func invalid(message string) error {
	return fmt.Errorf("%w。%s", ErrInvalid, message)
}

func checkJSON(raw []byte) error {
	if len(raw) > MaxBytes || !utf8.Valid(raw) || !json.Valid(raw) {
		return invalid("请提交不超过 32 KiB 的有效 UTF-8 JSON。")
	}
	return nil
}

func decode[T any](raw []byte, schema *jsonschema.Schema, out *T) error {
	if err := checkJSON(raw); err != nil {
		return err
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	value, err := readValue(decoder, 0)
	if err != nil {
		return err
	}
	resolved, err := schema.Resolve(nil)
	if err != nil {
		return ErrUnavailable
	}
	if err := resolved.Validate(value); err != nil {
		return invalid("请按模板说明检查字段、类型与长度。")
	}
	decoder = json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	if err := decoder.Decode(out); err != nil {
		return invalid("请按模板说明填写字段。")
	}
	return nil
}

func readValue(decoder *json.Decoder, depth int) (any, error) {
	if depth > 4 {
		return nil, invalid("展示字段嵌套超过规定层数。")
	}
	token, err := decoder.Token()
	if err != nil {
		return nil, invalid("JSON 字段不完整。")
	}
	switch number := token.(type) {
	case json.Number:
		value, ok := safeDisplayNumber(number)
		if !ok {
			return nil, invalid("数值须在安全范围内。")
		}
		return value, nil
	case json.Delim:
		switch number {
		case json.Delim('{'):
			object := make(map[string]any)
			for decoder.More() {
				key, _ := decoder.Token()
				name := key.(string) // checkJSON has already validated the JSON grammar.
				if _, exists := object[name]; exists {
					return nil, invalid("JSON 含重复字段。")
				}
				child, err := readValue(decoder, depth+1)
				if err != nil {
					return nil, err
				}
				object[name] = child
			}
			_, err = decoder.Token()
			return object, err
		case json.Delim('['):
			array := make([]any, 0)
			for decoder.More() {
				child, err := readValue(decoder, depth+1)
				if err != nil {
					return nil, err
				}
				array = append(array, child)
			}
			_, err = decoder.Token()
			return array, err
		}
	}
	return token, nil
}

// safeDisplayNumber checks the JSON decimal before rounding it for schema validation.
// The caller has already validated the JSON grammar.
func safeDisplayNumber(number json.Number) (float64, bool) {
	literal := number.String()
	mantissa := strings.TrimPrefix(literal, "-")
	sign := literal[:len(literal)-len(mantissa)]
	var exponentText string
	if i := strings.IndexAny(mantissa, "eE"); i >= 0 {
		mantissa, exponentText = mantissa[:i], mantissa[i+1:]
	}
	whole, fraction, _ := strings.Cut(mantissa, ".")
	digits := strings.TrimLeft(whole+fraction, "0")
	if digits == "" {
		zero, _ := strconv.ParseFloat(sign+"0", 64)
		return zero, true
	}

	var exponent int
	if exponentText != "" {
		var err error
		exponent, err = strconv.Atoi(exponentText)
		if err != nil {
			return 0, false
		}
	}

	limit := strconv.FormatInt(maxNumber, 10)
	point := len(digits) - len(fraction)
	// At this position the leading digit represents 1e-324. Smaller
	// positions always round to zero. Compare before adding the exponent.
	const minPoint = -323
	if exponent < minPoint-point || exponent > len(limit)-point {
		return 0, false
	}
	point += exponent
	if point == len(limit) {
		n := min(len(digits), len(limit))
		cmp := strings.Compare(digits[:n], limit[:n])
		if cmp > 0 || (cmp == 0 && strings.TrimRight(digits[n:], "0") != "") {
			return 0, false
		}
	}

	// The exponent is now bounded even if the original mantissa was long.
	normalized := sign + digits[:1] + "." + digits[1:] + "e" + strconv.Itoa(point-1)
	value, err := strconv.ParseFloat(normalized, 64)
	return value, err == nil && value != 0
}
