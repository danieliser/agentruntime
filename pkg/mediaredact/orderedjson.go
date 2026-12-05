package mediaredact

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
)

// node is an order-preserving JSON value. Redacted records are re-encoded
// from it so unrelated keys keep their original order.
type node struct {
	kind    nodeKind
	members []member
	items   []*node
	str     string
	literal string
}

type nodeKind uint8

const (
	kindObject nodeKind = iota + 1
	kindArray
	kindString
	kindLiteral
)

type member struct {
	key   string
	value *node
}

func (n *node) get(key string) *node {
	if n == nil || n.kind != kindObject {
		return nil
	}
	for _, m := range n.members {
		if m.key == key {
			return m.value
		}
	}
	return nil
}

func (n *node) getString(key string) (string, bool) {
	value := n.get(key)
	if value == nil || value.kind != kindString {
		return "", false
	}
	return value.str, true
}

func stringNode(value string) *node { return &node{kind: kindString, str: value} }

func literalNode(value string) *node { return &node{kind: kindLiteral, literal: value} }

func objectNode(members ...member) *node { return &node{kind: kindObject, members: members} }

func parseJSON(data []byte) (*node, error) {
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	value, err := parseValue(decoder)
	if err != nil {
		return nil, err
	}
	if _, err := decoder.Token(); err != io.EOF {
		return nil, fmt.Errorf("trailing data after JSON value")
	}
	return value, nil
}

func parseValue(decoder *json.Decoder) (*node, error) {
	token, err := decoder.Token()
	if err != nil {
		return nil, err
	}
	switch typed := token.(type) {
	case json.Delim:
		switch typed {
		case '{':
			object := &node{kind: kindObject}
			for decoder.More() {
				keyToken, err := decoder.Token()
				if err != nil {
					return nil, err
				}
				key, ok := keyToken.(string)
				if !ok {
					return nil, fmt.Errorf("object key is not a string")
				}
				value, err := parseValue(decoder)
				if err != nil {
					return nil, err
				}
				object.members = append(object.members, member{key: key, value: value})
			}
			if _, err := decoder.Token(); err != nil {
				return nil, err
			}
			return object, nil
		case '[':
			array := &node{kind: kindArray}
			for decoder.More() {
				value, err := parseValue(decoder)
				if err != nil {
					return nil, err
				}
				array.items = append(array.items, value)
			}
			if _, err := decoder.Token(); err != nil {
				return nil, err
			}
			return array, nil
		default:
			return nil, fmt.Errorf("unexpected delimiter %q", typed)
		}
	case string:
		return stringNode(typed), nil
	case json.Number:
		return literalNode(typed.String()), nil
	case bool:
		if typed {
			return literalNode("true"), nil
		}
		return literalNode("false"), nil
	case nil:
		return literalNode("null"), nil
	default:
		return nil, fmt.Errorf("unexpected JSON token %T", token)
	}
}

func encodeJSON(value *node) ([]byte, error) {
	var buffer bytes.Buffer
	if err := writeNode(&buffer, value); err != nil {
		return nil, err
	}
	return buffer.Bytes(), nil
}

func writeNode(buffer *bytes.Buffer, value *node) error {
	switch value.kind {
	case kindObject:
		buffer.WriteByte('{')
		for index, m := range value.members {
			if index > 0 {
				buffer.WriteByte(',')
			}
			if err := writeString(buffer, m.key); err != nil {
				return err
			}
			buffer.WriteByte(':')
			if err := writeNode(buffer, m.value); err != nil {
				return err
			}
		}
		buffer.WriteByte('}')
	case kindArray:
		buffer.WriteByte('[')
		for index, item := range value.items {
			if index > 0 {
				buffer.WriteByte(',')
			}
			if err := writeNode(buffer, item); err != nil {
				return err
			}
		}
		buffer.WriteByte(']')
	case kindString:
		return writeString(buffer, value.str)
	case kindLiteral:
		buffer.WriteString(value.literal)
	default:
		return fmt.Errorf("unknown JSON node kind %d", value.kind)
	}
	return nil
}

func writeString(buffer *bytes.Buffer, value string) error {
	var encoded bytes.Buffer
	encoder := json.NewEncoder(&encoded)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(value); err != nil {
		return err
	}
	buffer.Write(bytes.TrimSuffix(encoded.Bytes(), []byte{'\n'}))
	return nil
}
