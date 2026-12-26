package operatorauth

import (
	"context"
	"path/filepath"
)

type Request struct {
	Operation string
	Name      string
	Password  string
	Source    string
	Token     string
}

type Reply struct {
	Status int
	Token  string
}

type Client struct {
	PublicDir    string
	AuthorityUID uint32
}

func (c Client) Login(ctx context.Context, name, password, source, old string) (int, string) {
	r := call(ctx, filepath.Join(c.PublicDir, "login.sock"), c.AuthorityUID, Request{"login", name, password, source, old})
	return r.Status, r.Token
}

func (c Client) Check(ctx context.Context, token string) int {
	return call(ctx, filepath.Join(c.PublicDir, "query.sock"), c.AuthorityUID, Request{Operation: "check", Token: token}).Status
}

func (c Client) Logout(ctx context.Context, token string) int {
	return call(ctx, filepath.Join(c.PublicDir, "query.sock"), c.AuthorityUID, Request{Operation: "logout", Token: token}).Status
}

func Admin(ctx context.Context, dir string, uid uint32, req Request) int {
	return call(ctx, filepath.Join(dir, "admin.sock"), uid, req).Status
}

type SocketConfig struct {
	PublicDir  string
	AdminDir   string
	ConsoleUID uint32
	ConsoleGID uint32
}
