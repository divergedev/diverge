package deployer

import (
	"context"

	"github.com/divergedev/diverge/api/v1alpha1"
)

// LocalRoutingDeployer routes local and tunnel-backed Environments to Local while
// delegating all other Environments to Primary.
type LocalRoutingDeployer struct {
	Primary Deployer
	Local   Deployer
}

func (d *LocalRoutingDeployer) delegate(env *v1alpha1.Environment) Deployer {
	if IsLocalEnvironment(env) && d.Local != nil {
		return d.Local
	}
	return d.Primary
}

// Deploy delegates local/tunnel Environments to Local and others to Primary.
func (d *LocalRoutingDeployer) Deploy(ctx context.Context, env *v1alpha1.Environment) error {
	target := d.delegate(env)
	if target == nil {
		return nil
	}
	return target.Deploy(ctx, env)
}

// Teardown delegates local/tunnel Environments to Local and others to Primary.
func (d *LocalRoutingDeployer) Teardown(ctx context.Context, env *v1alpha1.Environment) error {
	target := d.delegate(env)
	if target == nil {
		return nil
	}
	return target.Teardown(ctx, env)
}

// Status delegates local/tunnel Environments to Local and others to Primary.
func (d *LocalRoutingDeployer) Status(ctx context.Context, env *v1alpha1.Environment) ([]ServiceStatus, error) {
	target := d.delegate(env)
	if target == nil {
		return nil, nil
	}
	return target.Status(ctx, env)
}
