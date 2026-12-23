// Copyright 2026 The OpenRiti Authors
// SPDX-License-Identifier: Apache-2.0

// Package substrate is the client for Agent Substrate's control API.
package substrate

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"os"
	"strings"
	"time"

	ateapi "go.ate.dev/substrate/api/ateapi/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/status"
)

// singletonName is the name Substrate gives the one policy an object can have.
const singletonName = "default"

const callTimeout = 30 * time.Second

// Config needs either ClientCertFile, a pod certificate bundle, or TokenFile, a ServiceAccount token.
type Config struct {
	Endpoint       string
	CAFile         string
	ClientCertFile string
	TokenFile      string
}

type Client struct {
	api     ateapi.ControlClient
	conn    *grpc.ClientConn
	timeout time.Duration
}

// Dial prepares a client. The connection is made on first use.
func Dial(cfg Config) (*Client, error) {
	if cfg.Endpoint == "" {
		return nil, errors.New("substrate: API endpoint is required")
	}
	if (cfg.ClientCertFile == "") == (cfg.TokenFile == "") {
		return nil, errors.New("substrate: set exactly one of a client certificate file and a token file")
	}
	serverName, _, err := net.SplitHostPort(cfg.Endpoint)
	if err != nil {
		return nil, fmt.Errorf("substrate: endpoint %q: %w", cfg.Endpoint, err)
	}
	tlsConfig, err := TLSConfig(cfg.CAFile, cfg.ClientCertFile, serverName)
	if err != nil {
		return nil, err
	}
	opts := []grpc.DialOption{
		grpc.WithTransportCredentials(credentials.NewTLS(tlsConfig)),
		grpc.WithDefaultServiceConfig(`{"loadBalancingConfig":[{"round_robin":{}}]}`),
	}
	if cfg.TokenFile != "" {
		opts = append(opts, grpc.WithPerRPCCredentials(tokenFile(cfg.TokenFile)))
	}
	target := cfg.Endpoint
	if !strings.Contains(target, "://") {
		target = "dns:///" + target
	}
	conn, err := grpc.NewClient(target, opts...)
	if err != nil {
		return nil, fmt.Errorf("substrate: dial %q: %w", cfg.Endpoint, err)
	}
	return &Client{api: ateapi.NewControlClient(conn), conn: conn, timeout: callTimeout}, nil
}

func (c *Client) Close() error {
	return c.conn.Close()
}

// TLSConfig reads both files again as needed, since the kubelet rotates them.
func TLSConfig(caFile, clientCertFile, serverName string) (*tls.Config, error) {
	if caFile == "" {
		return nil, errors.New("substrate: CA file is required")
	}
	if serverName == "" {
		return nil, errors.New("substrate: a server name is required to verify the server's certificate")
	}
	if _, err := loadCAs(caFile); err != nil {
		return nil, err
	}
	cfg := &tls.Config{
		MinVersion: tls.VersionTLS13,
		ServerName: serverName,
		// The CA bundle rotates, so the chain is checked against the file at each handshake.
		InsecureSkipVerify: true, //nolint:gosec // verified in VerifyConnection
		VerifyConnection: func(cs tls.ConnectionState) error {
			roots, err := loadCAs(caFile)
			if err != nil {
				return err
			}
			if len(cs.PeerCertificates) == 0 {
				return errors.New("substrate: server sent no certificate")
			}
			intermediates := x509.NewCertPool()
			for _, cert := range cs.PeerCertificates[1:] {
				intermediates.AddCert(cert)
			}
			_, err = cs.PeerCertificates[0].Verify(x509.VerifyOptions{
				Roots:         roots,
				Intermediates: intermediates,
				DNSName:       serverName,
			})
			return err
		},
	}
	if clientCertFile != "" {
		cfg.GetClientCertificate = func(*tls.CertificateRequestInfo) (*tls.Certificate, error) {
			cert, err := tls.LoadX509KeyPair(clientCertFile, clientCertFile)
			if err != nil {
				return nil, fmt.Errorf("substrate: load client certificate: %w", err)
			}
			return &cert, nil
		}
	}
	return cfg, nil
}

func loadCAs(file string) (*x509.CertPool, error) {
	pem, err := os.ReadFile(file)
	if err != nil {
		return nil, fmt.Errorf("substrate: read CA file: %w", err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(pem) {
		return nil, fmt.Errorf("substrate: CA file %q holds no certificate", file)
	}
	return pool, nil
}

type tokenFile string

func (t tokenFile) GetRequestMetadata(context.Context, ...string) (map[string]string, error) {
	token, err := os.ReadFile(string(t))
	if err != nil {
		return nil, fmt.Errorf("substrate: read token file: %w", err)
	}
	return map[string]string{"authorization": "Bearer " + strings.TrimSpace(string(token))}, nil
}

func (tokenFile) RequireTransportSecurity() bool { return true }

func IsNotFound(err error) bool { return status.Code(err) == codes.NotFound }

func IsAlreadyExists(err error) bool { return status.Code(err) == codes.AlreadyExists }

func IsInvalid(err error) bool { return status.Code(err) == codes.InvalidArgument }

// IsNoRoom reports that no worker can take the actor right now.
func IsNoRoom(err error) bool { return status.Code(err) == codes.ResourceExhausted }

// IsRefused reports an actor that crashed or is larger than every worker.
func IsRefused(err error) bool { return status.Code(err) == codes.FailedPrecondition }

// IsContended reports that another operation holds the actor.
func IsContended(err error) bool { return status.Code(err) == codes.Aborted }

func IsUnavailable(err error) bool {
	code := status.Code(err)
	return code == codes.Unavailable || code == codes.DeadlineExceeded
}

func (c *Client) ctx(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(ctx, c.timeout)
}

func ref(atespace, name string) *ateapi.ObjectRef {
	return &ateapi.ObjectRef{Atespace: atespace, Name: name}
}

func (c *Client) EnsureAtespace(ctx context.Context, name string) error {
	ctx, cancel := c.ctx(ctx)
	defer cancel()
	_, err := c.api.CreateAtespace(ctx, &ateapi.CreateAtespaceRequest{
		Atespace: &ateapi.Atespace{Metadata: &ateapi.ResourceMetadata{Name: name}},
	})
	if IsAlreadyExists(err) {
		return nil
	}
	return err
}

// DeleteAtespace deletes an atespace. Substrate refuses while anything is left in it.
func (c *Client) DeleteAtespace(ctx context.Context, name string) error {
	ctx, cancel := c.ctx(ctx)
	defer cancel()
	_, err := c.api.DeleteAtespace(ctx, &ateapi.DeleteAtespaceRequest{Atespace: &ateapi.ObjectRef{Name: name}})
	if IsNotFound(err) {
		return nil
	}
	return err
}

// EnsureAtespaceRole leaves the policy's other bindings alone.
func (c *Client) EnsureAtespaceRole(ctx context.Context, atespace, role string, members []string) error {
	ctx, cancel := c.ctx(ctx)
	defer cancel()
	target := &ateapi.ObjectRef{Name: atespace}
	get := &ateapi.GetAtespaceAccessPolicyRequest{Atespace: target, Name: singletonName}
	policy, err := c.api.GetAtespaceAccessPolicy(ctx, get)
	if IsNotFound(err) {
		_, err = c.api.CreateAtespaceAccessPolicy(ctx, &ateapi.CreateAtespaceAccessPolicyRequest{
			Atespace: target,
			AccessPolicy: &ateapi.AccessPolicy{
				Metadata: &ateapi.ResourceMetadata{Name: singletonName},
				Bindings: []*ateapi.Binding{{Role: role, Members: members}},
			},
		})
		if !IsAlreadyExists(err) {
			return err
		}
		policy, err = c.api.GetAtespaceAccessPolicy(ctx, get)
	}
	if err != nil {
		return err
	}
	for _, b := range policy.GetBindings() {
		if b.GetRole() == role && sameMembers(b.GetMembers(), members) {
			return nil
		}
	}
	bindings := make([]*ateapi.Binding, 0, len(policy.GetBindings())+1)
	for _, b := range policy.GetBindings() {
		if b.GetRole() != role {
			bindings = append(bindings, b)
		}
	}
	policy.Bindings = append(bindings, &ateapi.Binding{Role: role, Members: members})
	_, err = c.api.UpdateAtespaceAccessPolicy(ctx, &ateapi.UpdateAtespaceAccessPolicyRequest{
		Atespace: target, AccessPolicy: policy,
	})
	return err
}

func sameMembers(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	seen := make(map[string]struct{}, len(a))
	for _, m := range a {
		seen[m] = struct{}{}
	}
	for _, m := range b {
		if _, ok := seen[m]; !ok {
			return false
		}
	}
	return true
}

func (c *Client) GetActorTemplate(ctx context.Context, atespace, name string) (*ateapi.ActorTemplate, error) {
	ctx, cancel := c.ctx(ctx)
	defer cancel()
	return c.api.GetActorTemplate(ctx, &ateapi.GetActorTemplateRequest{ActorTemplate: ref(atespace, name)})
}

func (c *Client) CreateActorTemplate(ctx context.Context, template *ateapi.ActorTemplate) (*ateapi.ActorTemplate, error) {
	ctx, cancel := c.ctx(ctx)
	defer cancel()
	return c.api.CreateActorTemplate(ctx, &ateapi.CreateActorTemplateRequest{ActorTemplate: template})
}

// DeleteActorTemplate also deletes Substrate's golden actor and snapshot.
func (c *Client) DeleteActorTemplate(ctx context.Context, atespace, name string) error {
	ctx, cancel := c.ctx(ctx)
	defer cancel()
	_, err := c.api.DeleteActorTemplate(ctx, &ateapi.DeleteActorTemplateRequest{ActorTemplate: ref(atespace, name)})
	if IsNotFound(err) {
		return nil
	}
	return err
}

func (c *Client) GetActor(ctx context.Context, atespace, name string) (*ateapi.Actor, error) {
	ctx, cancel := c.ctx(ctx)
	defer cancel()
	return c.api.GetActor(ctx, &ateapi.GetActorRequest{Actor: ref(atespace, name)})
}

// CreateActor creates an actor from a template in the same atespace. It starts suspended.
func (c *Client) CreateActor(ctx context.Context, atespace, name, template string) (*ateapi.Actor, error) {
	ctx, cancel := c.ctx(ctx)
	defer cancel()
	return c.api.CreateActor(ctx, &ateapi.CreateActorRequest{Actor: &ateapi.Actor{
		Metadata:      &ateapi.ResourceMetadata{Atespace: atespace, Name: name},
		ActorTemplate: ref(atespace, template),
	}})
}

func (c *Client) DeleteActor(ctx context.Context, atespace, name string) error {
	ctx, cancel := c.ctx(ctx)
	defer cancel()
	_, err := c.api.DeleteActor(ctx, &ateapi.DeleteActorRequest{Actor: ref(atespace, name)})
	if IsNotFound(err) {
		return nil
	}
	return err
}

// SuspendActor returns once the snapshot is in durable storage.
func (c *Client) SuspendActor(ctx context.Context, atespace, name string) (*ateapi.Actor, error) {
	resp, err := c.api.SuspendActor(ctx, &ateapi.SuspendActorRequest{
		Actor:   ref(atespace, name),
		Options: &ateapi.SuspendOptions{Mode: ateapi.DurabilityMode_DURABILITY_MODE_SYNCHRONOUS},
	})
	if err != nil {
		return nil, err
	}
	return resp.GetActor(), nil
}

func (c *Client) ResumeActor(ctx context.Context, atespace, name string) (*ateapi.Actor, error) {
	resp, err := c.api.ResumeActor(ctx, &ateapi.ResumeActorRequest{Actor: ref(atespace, name)})
	if err != nil {
		return nil, err
	}
	return resp.GetActor(), nil
}

// SetEgressPolicy replaces any rules the actor had.
func (c *Client) SetEgressPolicy(ctx context.Context, atespace, name string, rules []*ateapi.EgressRule) error {
	ctx, cancel := c.ctx(ctx)
	defer cancel()
	actor := ref(atespace, name)
	_, err := c.api.CreateActorEgressPolicy(ctx, &ateapi.CreateActorEgressPolicyRequest{
		Actor: actor,
		EgressPolicy: &ateapi.EgressPolicy{
			Metadata: &ateapi.ResourceMetadata{Atespace: atespace, Name: singletonName},
			Rules:    rules,
		},
	})
	if !IsAlreadyExists(err) {
		return err
	}
	current, err := c.api.GetActorEgressPolicy(ctx, &ateapi.GetActorEgressPolicyRequest{
		Actor: actor, Name: singletonName,
	})
	if err != nil {
		return err
	}
	current.Rules = rules
	_, err = c.api.UpdateActorEgressPolicy(ctx, &ateapi.UpdateActorEgressPolicyRequest{
		Actor: actor, EgressPolicy: current,
	})
	return err
}
