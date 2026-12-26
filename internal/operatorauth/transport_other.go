//go:build !linux

package operatorauth

import "context"

func call(context.Context, string, uint32, Request) Reply   { return Reply{Status: Unavailable} }
func Serve(context.Context, *Authority, SocketConfig) error { return ErrState }
