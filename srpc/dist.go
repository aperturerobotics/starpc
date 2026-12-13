//go:build !js && !tinygo

package srpc

import "embed"

// DistSources contains the TypeScript srpc protocol messages, including the
// ErrorCode enum that downstream response messages import, for the web.
//
//go:embed rpcproto.pb.ts
var DistSources embed.FS
