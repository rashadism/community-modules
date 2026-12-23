# Agent Substrate runtime

Runs stateful, per-session workloads such as agents on [Agent Substrate](https://ate.dev), as OpenRiti components. Each session of an agent gets a sandbox of its own, which is suspended while idle and restored on the next call.

The chart `openriti-substrate-runtime` installs these in a data plane:

- The `AteTemplate` CRD, which describes one agent in one environment.
- `runtime-controller`, which turns each `AteTemplate` into an Agent Substrate atespace (Substrate's unit of isolation, one per project environment) and actor templates.
- `runtime-proxy`, the address every call to an agent arrives at. It checks who is calling and passes the call to the session's sandbox.
- `runtime-api`, which starts, suspends, wakes and deletes sessions, for components, for agents and for OpenRiti users.

## Install

### Prerequisites

- Kubernetes 1.37 or later.
- Agent Substrate, with its credential provider enabled.
- A Postgres database, and a Secret in the release namespace that holds its connection string under the key `connection-string`.

### Let the services into Agent Substrate

Agent Substrate has to accept `runtime-controller` and `runtime-api` on its API, and `runtime-api` and `runtime-proxy` on its router. With the namespace `openriti-substrate-runtime`, set these values on the Agent Substrate chart, keeping the entries you already have:

```yaml
ateApi:
  authorization:
    bootstrapOwners:
      - spiffe://cluster.local/ns/openriti-substrate-runtime/sa/runtime-controller
atenetRouter:
  ingressAllowedSPIFFEIDs:
    - spiffe://cluster.local/ns/openriti-substrate-runtime/sa/runtime-api
    - spiffe://cluster.local/ns/openriti-substrate-runtime/sa/runtime-proxy
```

Create the namespace and label it, since Agent Substrate's API admits only namespaces that carry this label. Give the chart a namespace of its own: anything that can run a pod as `runtime-controller` there can do anything in Agent Substrate.

```bash
kubectl create namespace openriti-substrate-runtime
```

```bash
kubectl label namespace openriti-substrate-runtime ate.dev/api-access=true
```

### Install the chart

```bash
helm upgrade --install openriti-substrate-runtime oci://cr.openriti.dev/openriti-platform/helm-charts/openriti-substrate-runtime --namespace openriti-substrate-runtime --set postgres.connectionStringSecretRef.name=<secret>
```

The services create their tables on first start. Helm does not update a chart's CRDs, so apply [`helm/crds`](helm/crds) yourself when upgrading.

Every project's agents leave the cluster through the same Agent Substrate egress gateway, and only each session's egress policy keeps them apart. Do not give anyone else edit access to atespaces on an install that OpenRiti uses.

### Apply the platform types

[`platform/`](platform) holds control plane resources, so apply them to the control plane:

```bash
kubectl apply -f platform/
```

- `ClusterProjectType/with-agents` gives each environment of a project a pool of Agent Substrate workers in a namespace of its own. Its `workerImage` has to be the worker image of your Agent Substrate release, so change the default or set it on each ProjectReleaseBinding. It also labels the project's namespace `ate.openriti.dev/atespace`. A project type of your own needs that label too, or its components get no token to call agents with.
- `ClusterComponentType/substrate-agent` has the workload type `proxy`. It renders an `AteTemplate` and a Service that is an alias of `runtime-proxy`. If you install the chart in another namespace, change the alias's `externalName` to match.
- `ClusterAuthzRole/substrate-session-viewer` and `substrate-session-operator` hold the actions for managing sessions.

### Let users manage sessions

`runtime-api` serves OpenRiti users when it knows where the OpenRiti API is. The route puts it on the data plane's gateway:

```yaml
userApi:
  openritiApiUrl: https://api.example.com
  http:
    enabled: true
    hostnames:
      - substrate.example.com
```

## Declaring an agent

An agent is a Component of type `proxy/substrate-agent` in a project of type `with-agents`. The image must be pinned by digest. CPU, memory and durations are written as strings, such as `"1"`, `512Mi` and `10m`. An agent's container has to:

- Serve HTTP on port 80.
- Keep what should survive a sleep under the state path, `/workspace` unless set otherwise. Unless the state level is `memory`, every wake starts a new process.
- Stay alive on SIGTERM.
- Start without the network. The first start of a revision has none, and the files it writes under the state path are copied into every session.
- Call only declared hosts, over HTTPS, and trust the CA bundle the platform mounts. The common CA environment variables point at it. Only outside hosts can be declared. Components of the agent's own project are reachable without declaring them, and nothing else in the cluster is.

`state.level` sets what a sleep keeps. `files`, the default, keeps the state path. `rootfs` also keeps what the container wrote elsewhere on its filesystem, apart from `/tmp` and `/dev/shm`. `memory` also keeps the running process, so a wake continues where the agent stopped. At `memory`, every session starts as a copy of the process from the revision's first start, so create whatever must differ between sessions when the first request arrives. Connections that were open before a sleep are gone after it.

A component shows as ready once its `AteTemplate` exists. Whether the agent can start sessions is in the `AteTemplate`'s `Ready` condition.

## Calling an agent

A component that depends on an agent gets the agent's address through `dependencies` on its Workload. Only components and agents of the same project environment can use it.

Every call carries a Kubernetes ServiceAccount token issued for the runtime. The chart's admission policy mounts that token in the containers of every component pod of a project whose namespace has the `ate.openriti.dev/atespace` label, and sets `ATE_TOKEN_FILE` to its path. Kubernetes renews the file, so read it for each call. The token does not reach the agent.

A session is started with an explicit call. `requestId` is chosen by the caller, and the same caller sending the same one again gets the same session:

```bash
curl -X POST -H "Authorization: Bearer $(cat $ATE_TOKEN_FILE)" -d '{"requestId": "user-42"}' $AGENT_URL/_ate/v1alpha1/sessions
```

Every other call names its session in the `X-Session-Id` header and goes to the session's sandbox, which is woken if it was asleep:

```bash
curl -H "Authorization: Bearer $(cat $ATE_TOKEN_FILE)" -H "X-Session-Id: $SESSION" $AGENT_URL/anything
```

| Call | Does |
|---|---|
| `POST /_ate/v1alpha1/sessions` | Starts a session |
| `GET /_ate/v1alpha1/sessions/{id}` | Returns the session and whether it is running or suspended |
| `POST /_ate/v1alpha1/sessions/{id}/suspend` | Suspends it now |
| `POST /_ate/v1alpha1/sessions/{id}/wake` | Wakes it now |
| `DELETE /_ate/v1alpha1/sessions/{id}` | Deletes it with its saved state |

Only the component that started a session can suspend or delete it. The full contract is in [`internal/api/session-api.yaml`](internal/api/session-api.yaml).

An agent that calls another agent adds the header `X-Actor-Token` with any value in place of the Bearer token. Agent Substrate replaces the value with a token that identifies the calling session. An agent sees, uses and manages only the sessions it started. It can suspend its own session with `POST http://runtime-api.openriti-substrate-runtime.svc.cluster.local/_ate/v1alpha1/session/suspend` and the same header.

## Managing sessions

Users manage an agent's sessions through `runtime-api`, with their OpenRiti token. Each call names a component in an environment with the query parameters `namespace`, `project`, `component` and `environment`, and `runtime-api` asks the OpenRiti API whether the user holds the action on that component.

| Call | Does | Action |
|---|---|---|
| `GET /api/v1alpha1/template` | Returns the agent's revisions and how many sessions are on each | `substrate.session:view` |
| `GET /api/v1alpha1/sessions` | Lists the sessions, newest first | `substrate.session:view` |
| `GET /api/v1alpha1/sessions/{id}` | Returns one session | `substrate.session:view` |
| `POST /api/v1alpha1/sessions/{id}/suspend` | Suspends it now | `substrate.session:update` |
| `POST /api/v1alpha1/sessions/{id}/wake` | Wakes it now | `substrate.session:update` |
| `DELETE /api/v1alpha1/sessions/{id}` | Deletes it with its saved state | `substrate.session:delete` |

The roles in [`platform/`](platform) hold these actions. A role binding can scope them to a namespace, a project or a component. OpenRiti does not accept conditions on a module's actions, so a binding cannot limit them to one environment.

## Logs and traces

An agent has no pod of its own, so its logs are found by the name of its actor template. `runtime-controller` names each one after the component it belongs to, and Agent Substrate writes that name on every line a session prints. The OpenSearch logs module turns the name back into the component's labels.

For traces, set `OTEL_EXPORTER_OTLP_ENDPOINT` on the Workload as for any component. `runtime-controller` adds the component's identity to `OTEL_RESOURCE_ATTRIBUTES` and lets the agent's sessions reach that collector, when its host is one of `traces.collectors` in the chart's values. The default is OpenRiti's own collector.

## Local setup

[substrate-openriti-samples](https://github.com/rashadism/substrate-openriti-samples) has the commands for a k3d cluster with OpenRiti, Agent Substrate and this chart, and sample agents to try.
