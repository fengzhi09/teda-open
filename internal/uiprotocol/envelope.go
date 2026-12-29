package uiprotocol

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"reflect"
	"strings"
	"time"
)

// Request 是统一入口的三字段请求封套。字段集合固定，不新增全局字段。
type Request struct {
	FuncName string          `json:"func_name"`
	FuncAuth string          `json:"func_auth"`
	FuncArgs json.RawMessage `json:"func_args"`
}

// Base 是每个成功输出的公共字段。
type Base struct {
	APIVersion string `json:"api_version"`
	RequestID  string `json:"request_id"`
	InstanceID string `json:"instance_id"`
}

// Problem 是稳定的错误体，不包含路径、凭据、堆栈或底层错误文本。
type Problem struct {
	Code      string `json:"code"`
	Message   string `json:"message"`
	Retryable bool   `json:"retryable"`
}

// ErrorResponse 是错误时的完整响应体。
type ErrorResponse struct {
	APIVersion string  `json:"api_version"`
	RequestID  string  `json:"request_id"`
	InstanceID string  `json:"instance_id"`
	Error      Problem `json:"error"`
}

// DecodeStrict 严格解码：未知字段、尾随 JSON 一律拒绝。
func DecodeStrict(raw []byte, dst any) error {
	typ := reflect.TypeOf(dst)
	if typ != nil && typ.Kind() == reflect.Pointer && typ.Elem().Kind() == reflect.Struct &&
		(len(bytes.TrimSpace(raw)) == 0 || bytes.TrimSpace(raw)[0] != '{') {
		return errors.New("JSON 必须为对象")
	}
	if err := checkShape(raw, reflect.TypeOf(dst)); err != nil {
		return err
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	var trailing any
	if err := dec.Decode(&trailing); !errors.Is(err, io.EOF) {
		return errors.New("JSON 之后还有多余内容")
	}
	return nil
}

func checkShape(raw []byte, typ reflect.Type) error {
	if typ == nil {
		return errors.New("JSON 目标缺失")
	}
	if typ.Kind() == reflect.Pointer {
		if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
			return nil
		}
		return checkShape(raw, typ.Elem())
	}
	if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		switch typ.Kind() {
		case reflect.Slice, reflect.Map, reflect.Interface:
			return nil
		default:
			return errors.New("非空字段不能为 null")
		}
	}
	if typ == reflect.TypeFor[json.RawMessage]() {
		return nil
	}
	if typ == reflect.TypeFor[time.Time]() {
		// 标准 time.Time 在 JSON 中编码为 RFC3339 字符串，不按普通结构体展开检查；
		// 具体时间格式由后续 json.Decoder.Decode 严格校验。
		var s string
		return json.Unmarshal(raw, &s)
	}
	switch typ.Kind() {
	case reflect.Struct:
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(raw, &fields); err != nil {
			return err
		}
		for i := 0; i < typ.NumField(); i++ {
			field := typ.Field(i)
			name := strings.Split(field.Tag.Get("json"), ",")[0]
			if name == "-" {
				continue
			}
			if field.Anonymous && name == "" {
				if err := checkShape(raw, field.Type); err != nil {
					return err
				}
				continue
			}
			if field.PkgPath != "" {
				continue
			}
			if name == "" {
				name = field.Name
			}
			if value, ok := fields[name]; ok {
				if err := checkShape(value, field.Type); err != nil {
					return err
				}
			}
		}
	case reflect.Slice, reflect.Array:
		var items []json.RawMessage
		if err := json.Unmarshal(raw, &items); err != nil {
			return err
		}
		for _, item := range items {
			if err := checkShape(item, typ.Elem()); err != nil {
				return err
			}
		}
	case reflect.Map:
		var entries map[string]json.RawMessage
		if err := json.Unmarshal(raw, &entries); err != nil {
			return err
		}
		for _, item := range entries {
			if err := checkShape(item, typ.Elem()); err != nil {
				return err
			}
		}
	}
	return nil
}
