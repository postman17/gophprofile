#!/usr/bin/env python3
"""Read-only acceptance checks against an explicitly selected cluster.

Does not deploy, scale, exec into, or delete workloads. Sends bounded GET traffic
through Ingress. Actual HPA scale-up is a separate gate requiring a baseline.
NetworkPolicy enforcement and in-flight shutdown require the runbook's probes.
"""
import argparse
import json
import os
import subprocess
import time
import urllib.parse
import urllib.request


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--context', required=True)
    parser.add_argument('--namespace', default='avatars')
    parser.add_argument('--release', default='gophprofile')
    parser.add_argument('--ingress-url', required=True)
    parser.add_argument('--prometheus-url', required=True)
    parser.add_argument('--grafana-url', required=True)
    parser.add_argument('--require-scale-up-from', type=int)
    args = parser.parse_args()
    selector = f'app.kubernetes.io/instance={args.release}'

    def resources(kind, labels=selector):
        result = subprocess.check_output(['kubectl', '--context', args.context, '-n', args.namespace,
                                          'get', kind, '-l', labels, '-o', 'json'], text=True)
        return json.loads(result)['items']

    def get_json(url, token=None):
        headers = {'Authorization': f'Bearer {token}'} if token else {}
        with urllib.request.urlopen(urllib.request.Request(url, headers=headers), timeout=15) as response:
            return json.load(response)

    def prom(query):
        result = get_json(args.prometheus_url.rstrip('/') + '/api/v1/query?' + urllib.parse.urlencode({'query': query}))
        assert result['status'] == 'success', result
        return result['data']['result']

    deployments = resources('deployments')
    assert {d['metadata']['labels']['app.kubernetes.io/component'] for d in deployments} == {'server', 'worker'}
    for deploy in deployments:
        assert deploy['status'].get('observedGeneration', 0) >= deploy['metadata']['generation'], 'Deployment is still reconciling'
        assert deploy['status'].get('availableReplicas', 0) >= deploy['spec'].get('replicas', 1), 'Unavailable replicas'
    api = next(d for d in deployments if d['metadata']['labels']['app.kubernetes.io/component'] == 'server')
    prefix = api['metadata']['name'].removesuffix('-server')
    assert api['status']['availableReplicas'] >= 2, 'Load balancing gate requires at least two ready API replicas'
    pods = [p for p in resources('pods') if p['metadata']['labels'].get('app.kubernetes.io/component') in ('server', 'worker')]
    for pod in pods:
        assert not pod['spec'].get('automountServiceAccountToken', True)
        assert pod['spec']['securityContext']['runAsNonRoot']
        assert any(c['type'] == 'Ready' and c['status'] == 'True' for c in pod['status']['conditions']), pod['metadata']['name']
        for container in pod['spec']['containers']:
            assert container['securityContext']['readOnlyRootFilesystem']
            assert not container['securityContext']['allowPrivilegeEscalation']
            assert container['resources'].get('limits') and container['resources'].get('requests')
    hpas = resources('hpa')
    assert len(hpas) == 2
    for hpa in hpas:
        assert any(c['type'] == 'ScalingActive' and c['status'] == 'True' for c in hpa['status'].get('conditions', [])), 'HPA metrics inactive'
    if args.require_scale_up_from is not None:
        server_hpa = next(h for h in hpas if h['spec']['scaleTargetRef']['name'] == api['metadata']['name'])
        assert server_hpa['status']['currentReplicas'] > args.require_scale_up_from, 'HPA has not scaled above the recorded baseline'
        assert server_hpa['status'].get('lastScaleTime'), 'HPA has not reported a scale event'
    assert resources('servicemonitor') and resources('prometheusrule') and resources('networkpolicy')
    targets = get_json(args.prometheus_url.rstrip('/') + '/api/v1/targets')['data']['activeTargets']
    app_targets = [t for t in targets if t['labels'].get('namespace') == args.namespace and t['labels'].get('job') in ('gophprofile-server', 'gophprofile-worker')]
    assert len(app_targets) >= len(pods) and all(t['health'] == 'up' for t in app_targets), 'Not all app pods are scraped'
    scope = f'namespace={json.dumps(args.namespace)},pod=~{json.dumps(prefix + "-(server|worker)-.*")}'
    assert prom(f'kube_pod_status_ready{{{scope},condition="true"}}'), 'kube-state-metrics data missing'
    assert prom(f'container_memory_working_set_bytes{{{scope},container=~"server|worker"}}'), 'kubelet/cAdvisor data missing'
    dashboard = get_json(args.grafana_url.rstrip('/') + '/api/dashboards/uid/gophprofile-kubernetes', os.environ.get('GRAFANA_TOKEN'))
    assert dashboard['dashboard']['panels'], 'Kubernetes dashboard is empty'
    rules = get_json(args.prometheus_url.rstrip('/') + '/api/v1/rules')['data']['groups']
    assert any(rule.get('name') == 'GophprofileReplicasUnavailable' for group in rules for rule in group['rules']), 'Kubernetes rules not loaded'
    route_scope = f'namespace={json.dumps(args.namespace)},job="gophprofile-server",route="/api/v1/users/:user_id/avatars",status="200"'
    query = f'sum by(pod) (http_requests_total{{{route_scope}}})'
    before = {item['metric']['pod']: float(item['value'][1]) for item in prom(query)}
    for _ in range(30):
        request = urllib.request.Request(args.ingress_url.rstrip('/') + '/api/v1/users/acceptance-check/avatars', headers={'Connection': 'close'})
        with urllib.request.urlopen(request, timeout=15) as response:
            assert response.status == 200
        time.sleep(.1)
    deadline = time.monotonic() + 90
    while True:
        after = {item['metric']['pod']: float(item['value'][1]) for item in prom(query)}
        served = [pod for pod, value in after.items() if value > before.get(pod, 0)]
        if len(served) >= 2:
            break
        assert time.monotonic() < deadline, 'Ingress traffic has not been observed on two replicas'
        time.sleep(2)
    print('PASS: deployments, ready pods, non-root/resources, HPA metrics, scrape targets, Kubernetes data, dashboards/rules and Ingress traffic across replicas')
    print('Scale-up gate:', 'PASS' if args.require_scale_up_from is not None else 'NOT VERIFIED (supply a recorded baseline after controlled load)')
    print('NetworkPolicy enforcement / in-flight shutdown: NOT VERIFIED by this read-only script; use README scenarios')


if __name__ == '__main__':
    main()
