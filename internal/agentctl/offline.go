// Copyright 2026 The A2A Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package agentctl

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"

	"github.com/a2aproject/a2a-serve/internal/access"
	"github.com/a2aproject/a2a-serve/internal/agentdir"
	"github.com/a2aproject/a2a-serve/internal/agentops"
	"github.com/a2aproject/a2a-serve/internal/contacts"
	"github.com/a2aproject/a2a-serve/internal/controlapi"
	"github.com/a2aproject/a2a-serve/internal/gossip"
	"github.com/a2aproject/a2a-serve/internal/pairings"
	"github.com/a2aproject/a2a-serve/internal/schedulesvc"
	"github.com/a2aproject/a2a-serve/internal/store"
)

// placeholderURL stands for the agent's URL in codes issued before its
// first start picked a port.
const placeholderURL = "<agent-url>"

// offline is the [Manager] of a stopped agent, which changes its database
// and config.yaml while it holds the agent directory locked. The agent
// picks the changes up when it starts.
type offline struct {
	*agentops.Service
	release func() error
	store   *store.Store
}

// openOffline opens the database of the agent in d, whose directory lock
// release releases. A config.yaml that parses but doesn't validate still
// opens, so that removing a messenger can repair it.
func openOffline(d agentdir.Dir, release func() error) (*offline, error) {
	cfg, err := d.ReadConfig()
	if err != nil {
		return nil, err
	}
	st, err := store.Open(d.DBPath())
	if err != nil {
		return nil, err
	}
	ads, err := gossip.Open(filepath.Join(d.StateDir(), "ads.json"), cfg.Name)
	if err != nil {
		return nil, errors.Join(err, st.Close())
	}
	base := cfg.LocalURL()
	if base == "" {
		base = placeholderURL
	}
	ops := agentops.New(agentops.Deps{
		Store:     st,
		Pairings:  pairings.New(pairings.Deps{Store: st, BaseURL: func() string { return base }, Ads: ads, Homes: d}),
		Contacts:  contacts.Service{Store: st},
		Schedules: schedulesvc.Service{Store: st, HasMessenger: cfg.HasMessenger},
		// A stopped agent runs with no secrets.
		Runtime: agentdir.NewRuntime(d, cfg, nil),
	})
	return &offline{Service: ops, release: release, store: st}, nil
}

// changedAccess returns who may call the agent in d with the saved config
// next, if that differs from the config old. The change is saved by then,
// so failing to count the pairings only leaves the report out.
func changedAccess(ctx context.Context, d agentdir.Dir, old, next *agentdir.Config, client *controlapi.Client, running bool) *controlapi.Access {
	n, err := pairingCounts(ctx, d, client, running)
	if err != nil {
		slog.Warn("counting the pairings to report who may call", "error", err)
		return nil
	}
	return agentops.ChangedAccess(access.DescribeConfig(old, access.NetworkOf(old), n), access.DescribeConfig(next, access.NetworkOf(next), n))
}

// pairingCounts counts the pairings of the agent in d, from the running
// server or from its database.
func pairingCounts(ctx context.Context, d agentdir.Dir, client *controlapi.Client, running bool) (_ access.Pairings, err error) {
	if running {
		st, err := client.Status(ctx)
		if err != nil {
			return access.Pairings{}, err
		}
		if st.Access == nil {
			return access.Pairings{}, nil
		}
		return access.Pairings{All: st.Access.Pairings, Owners: st.Access.OwnerPairings}, nil
	}
	if _, err := os.Stat(d.DBPath()); err != nil {
		return access.Pairings{}, nil
	}
	st, err := store.Open(d.DBPath())
	if err != nil {
		return access.Pairings{}, err
	}
	defer func() { err = errors.Join(err, st.Close()) }()
	all, err := st.Pairings(ctx)
	if err != nil {
		return access.Pairings{}, err
	}
	nodes, err := st.Nodes(ctx)
	if err != nil {
		return access.Pairings{}, err
	}
	return access.CountPairings(all, nodes), nil
}

// Close closes the database and releases the agent directory.
func (o *offline) Close() error { return errors.Join(o.store.Close(), o.release()) }

func (o *offline) Running() bool { return false }
