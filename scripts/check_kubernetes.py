#!/usr/bin/env python3
"""Render/lint Helm locally and check cross-resource deployment invariants.

No kubectl or cluster access. Requires Helm 3 and PyYAML (see requirements-checks.txt).
"""
import os
import subprocess
from pathlib import Path

import yaml

ROOT = Path(__file__).resolve().parents[1]
CHART = ROOT / 'deploy/helm/gophprofile'
HELM = os.environ.get('HELM', 'helm')


def labels_match(selector, labels):
    return all(labels.get(key) == value for key, value in selector.items())


def check(environment):
    values = CHART / f'values-{environment}.yaml'
    subprocess.run([HELM, 'lint', str(CHART), '--strict', '-f', str(values)], check=True)
    result = subprocess.check_output([HELM, 'template', 'gophprofile', str(CHART), '--namespace', 'avatars', '-f', str(values)], text=True)
    documents = [item for item in yaml.safe_load_all(result) if item]
    by_kind = {}
    for item in documents:
        by_kind.setdefault(item['kind'], []).append(item)
    deployments = by_kind['Deployment']
    assert len(deployments) == 2
    for deploy in deployments:
        spec = deploy['spec']['template']['spec']
        assert not spec['automountServiceAccountToken']
        assert spec['securityContext']['runAsNonRoot']
        container = spec['containers'][0]
        assert container['securityContext']['readOnlyRootFilesystem']
        assert container['securityContext']['capabilities']['drop'] == ['ALL']
        assert not container['securityContext']['allowPrivilegeEscalation']
        assert container['livenessProbe']['httpGet']['path'] == '/livez'
        assert container['readinessProbe']['httpGet']['path'] == '/readyz'
        assert 'requests' in container['resources'] and 'limits' in container['resources']
        assert labels_match(deploy['spec']['selector']['matchLabels'], deploy['spec']['template']['metadata']['labels'])
    for service in by_kind['Service']:
        matching = [d for d in deployments if labels_match(service['spec']['selector'], d['spec']['template']['metadata']['labels'])]
        assert len(matching) == 1
        ports = {p['name'] for p in matching[0]['spec']['template']['spec']['containers'][0]['ports']}
        assert all(p['targetPort'] in ports for p in service['spec']['ports'])
    for hpa in by_kind.get('HorizontalPodAutoscaler', []):
        assert hpa['spec']['minReplicas'] <= hpa['spec']['maxReplicas']
        target = hpa['spec']['scaleTargetRef']['name']
        assert any(d['metadata']['name'] == target for d in deployments)
        assert {m['resource']['name'] for m in hpa['spec']['metrics']} == {'cpu', 'memory'}
    if environment == 'prod':
        assert not by_kind.get('Secret'), 'Production credentials must not be stored in Helm release values'
        job = by_kind['Job'][0]
        assert job['metadata']['annotations']['helm.sh/hook'] == 'pre-install,pre-upgrade'
        assert job['spec']['template']['spec']['containers'][0]['command'] == ['gophprofile-migrate']
        secret_ref = job['spec']['template']['spec']['containers'][0]['env'][0]['valueFrom']['secretKeyRef']
        assert secret_ref == {'name': 'gophprofile-migrations', 'key': 'DATABASE_URL'}
        job_labels = job['spec']['template']['metadata']['labels']
        app_policy = next(p for p in by_kind['NetworkPolicy'] if 'helm.sh/hook' not in p['metadata'].get('annotations', {}))
        expression = app_policy['spec']['podSelector']['matchExpressions'][0]
        assert job_labels['app.kubernetes.io/component'] not in expression['values'], 'App egress must not expand migration privileges'
        monitor = by_kind['ServiceMonitor'][0]
        selected = [s for s in by_kind['Service'] if labels_match(monitor['spec']['selector']['matchLabels'], s['metadata']['labels'])]
        assert len(selected) == 2
        assert monitor['spec']['endpoints'][0]['port'] == 'metrics'
        for svc in selected:
            assert any(port['name'] == 'metrics' for port in svc['spec']['ports'])
    if environment == 'prod':
        assert by_kind.get('PrometheusRule'), 'Application/cluster alerts are not installed'
        dashboards = next(c for c in by_kind['ConfigMap'] if c['metadata']['name'].endswith('-dashboards'))
        assert 'gophprofile-kubernetes.json' in dashboards['data']
        import json
        for content in dashboards['data'].values():
            json.loads(content)
    print(f'{environment}: {len(documents)} resources; selectors, ports, hooks, probes and security verified')


def check_invalid_values():
    for args in [
        ['--set', 'image.tag=latest'],
        ['--set', 'server.autoscaling.minReplicas=11'],
        ['--set', 'worker.terminationGracePeriodSeconds=20'],
        ['--set', 'secret.create=true'],
    ]:
        result = subprocess.run([HELM, 'template', 'gophprofile', str(CHART), *args], capture_output=True)
        assert result.returncode != 0, f'Unsafe values accepted: {args}'
    print('Invalid/unsafe configurations rejected')


if __name__ == '__main__':
    subprocess.run(['python3', str(ROOT / 'scripts/sync_helm_observability.py'), '--check'], check=True)
    check('dev')
    check('prod')
    check_invalid_values()
