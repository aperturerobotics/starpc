// protoc-gen-starpc-blood generates Blood bindings for starpc services.
package main

import (
	"io"
	"os"

	pluginpb "github.com/aperturerobotics/protobuf-go-lite/types/pluginpb"
)

// main reports a failed plugin request and exits without a partial response.
func main() {
	if err := run(os.Stdin, os.Stdout); err != nil {
		// A failed diagnostic write cannot change the unsuccessful process outcome.
		_, _ = os.Stderr.WriteString("protoc-gen-starpc-blood: " + err.Error() + "\n")
		os.Exit(1)
	}
}

// run translates one protoc request read from in into a response written to out.
func run(in io.Reader, out io.Writer) error {
	// Decode the descriptor request.
	data, err := io.ReadAll(in)
	if err != nil {
		return err
	}
	req := &pluginpb.CodeGeneratorRequest{}
	if err := req.UnmarshalVT(data); err != nil {
		return err
	}

	// Generate the requested files and return them together.
	resp, err := generate(req)
	if err != nil {
		return err
	}
	data, err = resp.MarshalVT()
	if err != nil {
		return err
	}
	_, err = out.Write(data)
	return err
}
