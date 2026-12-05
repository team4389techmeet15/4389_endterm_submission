#!/usr/bin/env bash
# Check Linux service generation without downloads, installation or systemd.
set -euo pipefail
python3 - "$(dirname "$0")/setup-linux.sh" <<'PY'
import os
from pathlib import Path
import re
import shlex
import subprocess
import sys
import tempfile

source = Path(sys.argv[1]).read_text()
functions = source[source.index('unit_quote() {'):source.index('\nchosen=()')]
calls = re.findall(r'^ +write_unit .*?(?=\n +chosen\+=)', source, re.M | re.S)
calls = [re.sub(r'\n +ok [^\n]*', '', call) for call in calls]
assert len(calls) == 8, f'expected all 8 service templates, found {len(calls)}'

with tempfile.TemporaryDirectory(prefix='verity-services-') as temp:
    root = Path(temp).resolve() / 'Paths with spaces'
    tools = root / 'Local tools'
    units = root / 'User units'
    tools.mkdir(parents=True)
    units.mkdir()
    for name in ('docker', 'claude', 'llama-server'):
        tool = tools / name
        tool.write_text('#!/bin/sh\nexit 0\n')
        tool.chmod(0o755)
    values = {
        'unit_dir': str(units), 'helpers_dir': str(root / 'Helpers'),
        'helpers_state': str(root / 'State'), 'conf': str(root / 'Search config'),
        'anvil_bin': str(root / 'Helpers/foundry/anvil'),
        'tor_bin': str(root / 'Helpers/tor/tor/tor'),
        'helios_bin': str(root / 'Helpers/helios/helios'),
        'llama_model': str(root / 'Models/local model.gguf'),
        'ip': '127.0.0.1', 'anvil_port': '8545', 'sim_port': '8547',
        'tor_port': '9050', 'tor_http_port': '9080', 'helios_port': '8546',
        'searxng_port': '8888', 'llama_port': '8080', 'container': 'docker',
        'ref': 'fixture/image@sha256:fixture',
    }
    Path(values['llama_model']).parent.mkdir()
    Path(values['llama_model']).touch()
    assignments = '\n'.join(f'{k}={shlex.quote(v)}' for k, v in values.items())
    program = 'set -euo pipefail\n' + functions + '\n' + assignments + '\n'
    program += 'args=("$helpers_dir/bin/claude-companion" -https-proxy http://127.0.0.1:9080)\n' + '\n'.join(calls)
    env = dict(os.environ, PATH=str(tools) + ':' + os.environ['PATH'])
    subprocess.run(['/bin/bash', '-c', program], env=env, check=True)

    expected = {
        'verity-anvil': [values['anvil_bin'], '--host', '127.0.0.1', '--port', '8545',
                         '--chain-id', '31337', '--state', str(root / 'State/anvil-state.json'), '--state-interval', '30'],
        'verity-sim': [values['anvil_bin'], '--host', '127.0.0.1', '--port', '8547'],
        'verity-detector': [str(root / 'Helpers/bin/verity-detector')],
        'verity-tor': [values['tor_bin'], '-f', str(root / 'Helpers/torrc'), '--defaults-torrc', str(root / 'Helpers/torrc.defaults')],
        'verity-helios': [values['helios_bin'], 'ethereum', '--network', 'sepolia',
                         '--rpc-bind-ip', '127.0.0.1', '--rpc-port', '8546', '--execution-rpc',
                         '${HELIOS_EXECUTION_RPC}', '--consensus-rpc', 'https://www.lightclientdata.org'],
        'verity-searxng': [str(tools / 'docker'), 'run', '--rm', '--name', 'verity-searxng',
                          '-p', '127.0.0.1:8888:8080', '-v', str(root / 'Search config') + ':/etc/searxng:Z', values['ref']],
        'verity-claude': [str(root / 'Helpers/bin/claude-companion'), '-https-proxy', 'http://127.0.0.1:9080'],
        'verity-llama': [str(tools / 'llama-server'), '--host', '127.0.0.1', '--port', '8080', '--model', values['llama_model']],
    }
    for name, argv in expected.items():
        content = (units / (name + '.service')).read_text()
        command = next(line.removeprefix('ExecStart=') for line in content.splitlines() if line.startswith('ExecStart='))
        assert shlex.split(command) == argv, (name, command)
    for name, directive, value in (
        ('verity-tor', 'Environment', 'LD_LIBRARY_PATH=' + str(root / 'Helpers/tor/tor')),
        ('verity-claude', 'Environment', 'PATH=' + str(tools) + ':/usr/bin:/bin'),
        ('verity-helios', 'EnvironmentFile', str(root / 'State/helios.env')),
        ('verity-searxng', 'ExecStartPre', None),
        ('verity-searxng', 'ExecStop', None),
    ):
        content = (units / (name + '.service')).read_text()
        encoded = next(line.split('=', 1)[1] for line in content.splitlines() if line.startswith(directive + '='))
        if value is not None:
            assert shlex.split(encoded) == [value], (directive, encoded)
        else:
            command = shlex.split(encoded.removeprefix('-'))
            assert command == [str(tools / 'docker')] + (['rm', '-f', 'verity-searxng'] if directive == 'ExecStartPre' else ['stop', 'verity-searxng'])

    tricky = '/tmp/Model 50%/$HOME/quote"and\\slash'
    encoded = subprocess.check_output(['/bin/bash', '-c', functions + '\nunit_command "$1"', 'test', tricky], text=True)
    assert '%%' in encoded and '$$HOME' in encoded
    assert shlex.split(encoded)[0].replace('%%', '%').replace('$$', '$') == tricky
print('All 8 service templates preserve paths with spaces; quoting and literal specifiers passed.')
PY
