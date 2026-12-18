package main

// #include <stdint.h>
import "C"

import (
	"unsafe"

	"github.com/moraxyc/cpa-reductant/internal/adapter"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	wire "github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi/v2"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi/v2/native"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi/v2/pb"
)

// The host prefers ABI 2 and falls back to ABI 1 only when this symbol is absent.
//
//export cliproxy_plugin_init_v2
func cliproxy_plugin_init_v2(hostTable, pluginTable unsafe.Pointer) C.int {
	return C.int(native.Init(hostTable, pluginTable, invoke, plugin.Shutdown))
}

func invoke(call *wire.Call) (*wire.Result, error) {
	client := call.HostClient()
	host.v2.Store(&client)
	method := call.Method()
	if method == pluginabi.MethodPluginQuiesce {
		return nil, nil
	}
	result, err := plugin.DispatchRequest(method, adapter.FrameRequest(call.Decode))
	if err != nil {
		return nil, err
	}
	out := &wire.Result{Data: result}
	if method == pluginabi.MethodExecutorExecuteStream {
		// Each chunk is emitted by forwardStream's goroutine, never inline.
		out.Mode = pb.StreamMode_ASYNC
	}
	return out, nil
}
