package core

import (
	"context"
	"fmt"
	"regexp"
	"strconv"

	"deploy-core/internal/apierr"
)

// The interface and Deploy are published separately. What must match is not their version but
// the contract between them: `info.version` of api/openapi.yaml, "major.minor".
//   - minor: something was added. An older interface keeps working, a newer one does not.
//   - major: something was removed or changed. Both sides must have the same.
// The interface sends the contract it was built for with every request.

const contractLabel = "deploy.interface.contract"

var contractForm = regexp.MustCompile(`^(\d{1,6})\.(\d{1,6})$`)

func parseContract(s string) (major, minor int, ok bool) {
	m := contractForm.FindStringSubmatch(s)
	if m == nil {
		return 0, 0, false
	}
	major, _ = strconv.Atoi(m[1])
	minor, _ = strconv.Atoi(m[2])
	return major, minor, true
}

// Incompatible returns why an interface cannot drive a Deploy offering the contract server, or nil.
func Incompatible(ui, server string) error {
	um, un, ok := parseContract(ui)
	sm, sn, ok2 := parseContract(server)
	switch {
	case !ok || !ok2:
		return incompatible("unknown compatibility between the interface and Deploy")
	case um < sm:
		return incompatible("the interface is too old for this server: update the interface first")
	case um > sm || un > sn:
		return incompatible("this server is too old for the interface: update Deploy on the server first")
	}
	return nil
}

func incompatible(f string, a ...any) error {
	return apierr.Conflict("incompatible_version", f, a...)
}

type contractKey struct{}

// WithContract keeps the contract announced by the calling interface.
func WithContract(ctx context.Context, contract string) context.Context {
	return context.WithValue(ctx, contractKey{}, contract)
}

// interfaceContract: the calling interface, otherwise the one installed on this machine, otherwise "".
func (e *Engine) interfaceContract(ctx context.Context) string {
	if c, _ := ctx.Value(contractKey{}).(string); c != "" {
		return c
	}
	if c := e.interfaceContainer(ctx); c != nil {
		return c.Labels[contractLabel]
	}
	return ""
}

// releaseBlocker: a version the interface could not drive is never installed.
func (e *Engine) releaseBlocker(ctx context.Context, r *Release) string {
	ui := e.interfaceContract(ctx)
	if ui == "" || Incompatible(ui, r.Contract) == nil {
		return ""
	}
	if _, _, ok := parseContract(r.Contract); !ok {
		return "this version doesn't say which interfaces it works with"
	}
	return fmt.Sprintf("version %s doesn't work with the current interface: update the interface first", r.Version)
}

// checkInterfaceImage refuses an interface that could not drive this server. One from a newer
// major is accepted: it is the way to move on, and it then asks to update the server.
func (e *Engine) checkInterfaceImage(ctx context.Context, image string) error {
	i, err := e.Docker.Raw().ImageInspect(ctx, image)
	if err != nil || i.Config == nil || i.Config.Labels[contractLabel] == "" {
		return nil // not ours: the requests of the interface are checked anyway
	}
	ui := i.Config.Labels[contractLabel]
	um, _, ok := parseContract(ui)
	sm, _, _ := parseContract(e.Opts.Contract)
	if ok && um > sm {
		return nil
	}
	return Incompatible(ui, e.Opts.Contract)
}
