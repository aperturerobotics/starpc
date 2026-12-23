package main

import (
	"slices"
	"strings"

	"github.com/aperturerobotics/protobuf-go-lite/types/descriptorpb"
	"github.com/pkg/errors"
)

// keywords are the Blood words that need an r# prefix when used as a name, as
// Blood's own Protobuf generator lists them.
var keywords = strings.Fields(`
	Self String Substring _ all any as assert break buf bundle catch const
	continue copy default defer dyn else ensures enum errdefer extern fail fails
	false fn for fork from if impl in is layer let linear loop match move mut
	namespace needs priv provide pub quote race recur region requires return
	scope self service shareable simd struct suspends test trait true try type
	view where while
`)

// messageName is the Blood name of a Protobuf message.
type messageName struct {
	// pkg is the Protobuf package that declares the message.
	pkg string
	// name is the message's name within its Blood namespace.
	name string
}

// messageNames maps fully qualified Protobuf names, with their leading dot, to
// Blood names.
type messageNames map[string]messageName

// newMessageNames indexes every message declared in files.
func newMessageNames(files []*descriptorpb.FileDescriptorProto) messageNames {
	names := make(messageNames)
	for _, file := range files {
		scope := ""
		if pkg := file.GetPackage(); pkg != "" {
			scope = "." + pkg
		}
		names.add(file.GetPackage(), scope, "", file.GetMessageType())
	}
	return names
}

// add indexes messages declared in scope and the messages nested in them. Blood
// joins the names of nested messages with an underscore.
func (n messageNames) add(pkg, scope, prefix string, messages []*descriptorpb.DescriptorProto) {
	for _, message := range messages {
		full := scope + "." + message.GetName()
		name := prefix + message.GetName()
		n[full] = messageName{pkg: pkg, name: name}
		n.add(pkg, full, name+"_", message.GetNestedType())
	}
}

// resolve returns the Blood path of the message named full, as written in the
// namespace of the Protobuf package pkg.
func (n messageNames) resolve(pkg, full string) (string, error) {
	// Find the declaration, which protoc includes for every imported type.
	message, ok := n[full]
	if !ok {
		return "", errors.Errorf("unknown message type %q", full)
	}

	// Qualify a message only when it belongs to another namespace.
	name := escapeIdent(message.name)
	if message.pkg == pkg || message.pkg == "" {
		return name, nil
	}
	return namespace(message.pkg) + "." + name, nil
}

// namespace returns the Blood namespace of a Protobuf package.
func namespace(pkg string) string {
	segments := strings.Split(pkg, ".")
	for i, segment := range segments {
		segments[i] = escapeIdent(segment)
	}
	return strings.Join(segments, ".")
}

// escapeIdent returns name in the form Blood accepts when it is a keyword.
func escapeIdent(name string) string {
	if slices.Contains(keywords, name) {
		return "r#" + name
	}
	return name
}

// snakeCase converts a Protobuf name to snake case. It splits an acronym from
// the word after it, so GetURLPath becomes get_url_path.
func snakeCase(name string) string {
	var out strings.Builder
	for i := range len(name) {
		if startsWord(name, i) {
			out.WriteByte('_')
		}
		out.WriteString(strings.ToLower(name[i : i+1]))
	}
	return out.String()
}

// startsWord reports whether the letter at i begins a new word of name.
func startsWord(name string, i int) bool {
	if i == 0 || !isUpper(name[i]) {
		return false
	}
	nextLower := i+1 < len(name) && isLower(name[i+1])
	return isLower(name[i-1]) || (isUpper(name[i-1]) && nextLower)
}

// upperCamel joins the underscore-separated words of name, capitalizing each.
func upperCamel(name string) string {
	var out strings.Builder
	for word := range strings.SplitSeq(name, "_") {
		if word != "" {
			out.WriteString(strings.ToUpper(word[:1]) + word[1:])
		}
	}
	return out.String()
}

// isUpper reports whether b is an ASCII upper case letter.
func isUpper(b byte) bool { return b >= 'A' && b <= 'Z' }

// isLower reports whether b is an ASCII lower case letter.
func isLower(b byte) bool { return b >= 'a' && b <= 'z' }
