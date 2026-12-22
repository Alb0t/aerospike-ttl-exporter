# Show recipes when run with no args
default:
    @just --list

binary := "aerospike-ttl-exporter-linux-amd64"
config := "testconf.yaml"
ssh_user := env_var_or_default("SSH_USER", env_var("USER"))
remote_dir := "/tmp"

# Cross-compile, scp, and run on remote host (set AS_USER/AS_PASS to override creds)
deploy hostname: build
    #!/usr/bin/env bash
    set -euo pipefail
    deploy_config="{{config}}"
    if [[ -n "${AS_USER:-}" || -n "${AS_PASS:-}" ]]; then
        deploy_config="/tmp/.deploy-conf-$$.yaml"
        cp {{config}} "$deploy_config"
        [[ -n "${AS_USER:-}" ]] && sed -i'' -e "s|^ *username:.*|  username: $AS_USER|" "$deploy_config"
        [[ -n "${AS_PASS:-}" ]] && sed -i'' -e "s|^ *password:.*|  password: $AS_PASS|" "$deploy_config"
        trap 'rm -f "$deploy_config"' EXIT
    fi
    echo "==> Deploying to {{ssh_user}}@{{hostname}}:{{remote_dir}}/"
    ssh {{ssh_user}}@{{hostname}} "rm -rf {{remote_dir}}/{{config}}"
    scp {{binary}} {{ssh_user}}@{{hostname}}:{{remote_dir}}/
    scp "$deploy_config" {{ssh_user}}@{{hostname}}:{{remote_dir}}/{{config}}
    echo "==> Running on {{hostname}}..."
    ssh {{ssh_user}}@{{hostname}} '{{remote_dir}}/{{binary}} -configFile {{remote_dir}}/{{config}}'

# Unit tests (bucket resolvers, gauges, discovery, config decode)
test:
    #!/usr/bin/env bash
    set -euo pipefail
    source scripts/docker-go.sh
    docker_go -- sh -ec '
        bad=$(gofmt -l .)
        if [ -n "$bad" ]; then
            echo "gofmt needed on: $bad" >&2
            exit 1
        fi
        go test ./...
    '

# Run locally against a remote Aerospike node (set AS_USER/AS_PASS to override creds)
run-remote remotenode:
    #!/usr/bin/env bash
    set -euo pipefail
    source scripts/docker-go.sh
    run_config=$(mktemp /tmp/testconf-local.XXXXXXXX)
    trap 'rm -f "$run_config"' EXIT
    sed 's/aerospikeAddr:.*/aerospikeAddr: {{remotenode}}/' {{config}} > "$run_config"
    if [[ -n "${AS_USER:-}" || -n "${AS_PASS:-}" ]]; then
        [[ -n "${AS_USER:-}" ]] && sed -i'' -e "s|^ *username:.*|  username: $AS_USER|" "$run_config"
        [[ -n "${AS_PASS:-}" ]] && sed -i'' -e "s|^ *password:.*|  password: $AS_PASS|" "$run_config"
    fi
    echo "==> Running against {{remotenode}} (config: $run_config)"
    port=$(awk '/^[[:space:]]*listenPort:/ {split($2, a, ":"); print a[length(a)]; exit}' "$run_config" | tr -cd '0-9')
    docker_go -p "127.0.0.1:$port:$port" -v "$run_config:/tmp/config.yaml:ro" -- go run . -configFile /tmp/config.yaml

# Build only (no deploy)
build:
    #!/usr/bin/env bash
    set -euo pipefail
    source scripts/docker-go.sh
    docker_go -e CGO_ENABLED=0 -e GOOS=linux -e GOARCH=amd64 -- go build -ldflags="-s -w" -o {{binary}} .

# ULTIMATE SAFETY TEST: hermetic docker proof the exporter never writes (gen stable), with a negative control proving the test can detect a write
gen-check:
    ./scripts/gen-stability-test.sh

# Functional, recovery, PKI and multi-node tests against disposable servers
e2e:
    bash scripts/e2e/run.sh
    bash scripts/e2e/parity.sh

# Live load, scrape latency, shutdown under backpressure and metadata timeout
stress:
    bash scripts/e2e/stress.sh

# Combined statement coverage with the CI floor
coverage:
    bash scripts/coverage.sh
