#!/usr/bin/env python3
"""Check the deployment image locally with isolated, disposable Compose resources.

No Kubernetes access or published ports. Builds are separate; pass the tested
image with GOPHPROFILE_TEST_IMAGE (default: gophprofile:k8s-local-check).
"""
import json
import os
import subprocess
import tempfile
import re
import time
import uuid
from pathlib import Path

ROOT = Path(__file__).resolve().parents[1]


def main():
    project = 'gophprofile-check-' + uuid.uuid4().hex[:10]
    image = os.environ.get('GOPHPROFILE_TEST_IMAGE', 'gophprofile:k8s-local-check')
    env = dict(os.environ, MINIO_ROOT_PASSWORD='gophprofile123')
    with tempfile.TemporaryDirectory(prefix='gophprofile-image-') as temp:
        override = Path(temp) / 'compose.yaml'
        common = f'''
    image: {json.dumps(image)}
    read_only: true
    cap_drop: [ALL]
    security_opt: [no-new-privileges:true]
    tmpfs: ["/tmp:rw,noexec,nosuid,size=64m,uid=10001,gid=10001"]
    environment:
      HTTP_ADDR: ":8080"
      OTEL_EXPORTER_OTLP_ENDPOINT: ""
      MIGRATE_ON_START: "false"
      KAFKA_AUTO_CREATE_TOPICS: "true"
      RATE_LIMIT_RPS: "20"
      RATE_LIMIT_BURST: "5"
      CIRCUIT_BREAKER_FAILURES: "2"
      CIRCUIT_BREAKER_OPEN_TIMEOUT: "1s"
      DEPENDENCY_TIMEOUT: "2s"
'''
        override.write_text('''services:
  postgres:
    ports: !reset []
  minio:
    ports: !reset []
  kafka:
    ports: !reset []
  server:
    ports: !reset []
''' + common + '  worker:\n' + common)
        base = ['docker', 'compose', '-p', project, '-f', str(ROOT / 'docker-compose.yaml'), '-f', str(override)]

        def compose(*args, capture=False):
            return subprocess.run(base + list(args), env=env, check=True,
                                  stdout=subprocess.PIPE if capture else None,
                                  stderr=subprocess.PIPE if capture else None, text=True)

        def probe(service, path, port):
            result = subprocess.run(base + ['exec', '-T', service, 'wget', '-q', '-O-', f'http://127.0.0.1:{port}{path}'],
                                    env=env, capture_output=True, text=True, timeout=10)
            return result.returncode == 0

        def wait_ready(service, port):
            deadline = time.monotonic() + 60
            while time.monotonic() < deadline:
                if probe(service, '/readyz', port):
                    return
                time.sleep(1)
            raise AssertionError(f'{service} did not become ready')

        try:
            print('Starting isolated PostgreSQL, MinIO and Kafka:', project, flush=True)
            compose('up', '-d', '--wait', '--wait-timeout', '180', 'postgres', 'minio', 'kafka')
            print('Running the migration command before API/worker startup', flush=True)
            compose('run', '--rm', '--no-deps', '--entrypoint', 'gophprofile-migrate', 'server')
            schema = compose('exec', '-T', 'postgres', 'psql', '-U', 'gophprofile', '-d', 'gophprofile', '-tAc',
                             "SELECT count(*) FROM information_schema.tables WHERE table_name IN ('avatars','processed_events')", capture=True)
            assert schema.stdout.strip() == '2', schema.stdout
            compose('up', '-d', '--no-build', 'server', 'worker')
            wait_ready('server', 8080)
            wait_ready('worker', 9090)
            schema = compose('exec', '-T', 'server', 'wget', '-q', '-O-', 'http://127.0.0.1:8080/openapi.yaml', capture=True)
            assert 'openapi: 3.0.3' in schema.stdout
            for service in ('server', 'worker'):
                container = compose('ps', '-q', service, capture=True).stdout.strip()
                data = json.loads(subprocess.check_output(['docker', 'inspect', container], text=True))[0]
                assert data['Config']['User'] == '10001:10001'
                assert data['HostConfig']['ReadonlyRootfs']
            print('Non-root/read-only API and worker are ready; bundled OpenAPI is available', flush=True)
            # Exercise S3 streaming through the guarded adapter, not just probes.
            from smoke_observability import png
            boundary = 'acceptance-image'
            body = (f'--{boundary}\r\nContent-Disposition: form-data; name="file"; filename="image.png"\r\nContent-Type: image/png\r\n\r\n').encode() + png() + f'\r\n--{boundary}--\r\n'.encode()
            # A normal HTTP client must keep its socket open until the response;
            # raw netcat half-closes on stdin EOF, canceling Go's request context.
            client_code = (
                "import sys,urllib.request; "
                "request=urllib.request.Request('http://server:8080/api/v1/avatars', data=sys.stdin.buffer.read(), "
                f"headers={{'X-User-ID':'acceptance','Content-Type':'multipart/form-data; boundary={boundary}'}}); "
                "sys.stdout.buffer.write(urllib.request.urlopen(request,timeout=15).read())"
            )
            uploaded = subprocess.run(['docker','run','--rm','--network',project+'_default','--read-only',
                                       '--cap-drop','ALL','--security-opt','no-new-privileges:true',
                                       '--user','10001:10001','-e','PYTHONDONTWRITEBYTECODE=1','-i',
                                       'python:3.14-alpine','python','-c',client_code],
                                      input=body,capture_output=True,check=True)
            avatar = json.loads(uploaded.stdout)
            path = '/api/v1/avatars/' + avatar['id']
            deadline = time.monotonic() + 30
            while True:
                metadata = json.loads(compose('exec', '-T', 'server', 'wget', '-q', '-O-', 'http://127.0.0.1:8080' + path + '/metadata', capture=True).stdout)
                if metadata['processing_status'] == 'completed':
                    break
                assert time.monotonic() < deadline, metadata
                time.sleep(.3)
            for query in ['', '?size=100x100']:
                compose('exec', '-T', 'server', 'wget', '-q', '-O', '/tmp/download', 'http://127.0.0.1:8080' + path + query)
                assert int(compose('exec', '-T', 'server', 'wc', '-c', '/tmp/download', capture=True).stdout.split()[0]) > 0
            print('Upload, worker thumbnails and guarded S3 streaming verified', flush=True)
            # One in-container burst avoids docker-exec overhead masking throttling.
            burst = compose('exec', '-T', 'server', 'sh', '-c', 'i=0; while [ "$i" -lt 40 ]; do wget -S -O /dev/null http://127.0.0.1:8080/api/v1/users/acceptance/avatars; i=$((i+1)); done; true', capture=True)
            assert '429' in burst.stderr, 'Rate limiter did not reject burst traffic'
            assert probe('server', '/livez', 8080), 'Rate limiting blocked liveness'
            time.sleep(.4)
            print('Burst traffic rejected with 429; liveness remains available', flush=True)
            compose('stop', '--timeout', '5', 'postgres')
            assert probe('server', '/livez', 8080), 'Dependency failure broke liveness'
            assert not probe('server', '/readyz', 8080), 'Readiness ignored database outage'
            for _ in range(3):
                result = subprocess.run(base + ['exec', '-T', 'server', 'wget', '-S', '-O-', 'http://127.0.0.1:8080/api/v1/users/acceptance/avatars'], env=env, capture_output=True, text=True)
                assert '503' in result.stderr, result.stderr
            metrics = compose('exec', '-T', 'server', 'wget', '-q', '-O-', 'http://127.0.0.1:9090/metrics', capture=True).stdout
            assert re.search(r'dependency_circuit_state\{dependency="postgres"\} 2', metrics), 'Database circuit did not open'
            compose('start', 'postgres')
            wait_ready('server', 8080)
            time.sleep(1.1)
            compose('exec', '-T', 'server', 'wget', '-q', '-O-', 'http://127.0.0.1:8080/api/v1/users/acceptance/avatars', capture=True)
            metrics = compose('exec', '-T', 'server', 'wget', '-q', '-O-', 'http://127.0.0.1:9090/metrics', capture=True).stdout
            assert re.search(r'dependency_circuit_state\{dependency="postgres"\} 0', metrics), 'Database circuit did not recover'
            print('Dependency outage: readiness fails, liveness survives; circuit opens and recovers', flush=True)
            compose('stop', '--timeout', '60', 'server', 'worker')
            for service in ('server', 'worker'):
                container = compose('ps', '-a', '-q', service, capture=True).stdout.strip()
                data = json.loads(subprocess.check_output(['docker', 'inspect', container], text=True))[0]
                assert data['State']['ExitCode'] == 0, data['State']
                assert not data['State']['OOMKilled']
            print('API and worker gracefully exited with status 0', flush=True)
        except Exception:
            compose('logs', '--tail', '25', 'server', 'worker')
            raise
        finally:
            # Only resources under this invocation's unique project are removed.
            compose('down', '--volumes', '--remove-orphans', '--timeout', '10')


if __name__ == '__main__':
    main()
