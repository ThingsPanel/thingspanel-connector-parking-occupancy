"""Run an isolated parking connector -> managed binding fixture -> Mosquitto E2E."""

from contextlib import ExitStack
import json
import os
from pathlib import Path
import socket
import subprocess
import tempfile
import threading
import time
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from urllib.parse import urlencode
from urllib.request import urlopen

MODULE = Path(__file__).resolve().parent.parent


def free_port():
    with socket.socket() as sock:
        sock.bind(("127.0.0.1", 0))
        return sock.getsockname()[1]


bindings = []
source_reads = []


class Fixture(BaseHTTPRequestHandler):
    def log_message(self, *_args):
        pass

    def reply(self, payload, status=200):
        body = json.dumps(payload).encode()
        self.send_response(status)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def do_GET(self):
        if self.path == "/v1/parking/snapshots":
            source_reads.append(time.monotonic())
            return self.reply({"facilities": [{"id": "north-lot", "name": "North Lot", "capacity": 80,
                                                 "occupied": 31, "available": 49,
                                                 "observed_at": time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime()),
                                                 "status": "open"}]})
        self.send_error(404)

    def do_POST(self):
        if self.headers.get("Authorization") != "Bearer runtime-e2e-token":
            return self.send_error(401)
        req = json.loads(self.rfile.read(int(self.headers.get("Content-Length", "0"))))
        if req.get("service_identifier") != "parking-occupancy":
            return self.send_error(403)
        if self.path == "/api/v1/plugin/service/access/list":
            return self.reply({"code": 200, "data": list(bindings)})
        if self.path == "/api/v1/plugin/heartbeat":
            return self.reply({"code": 200, "data": {}})
        self.send_error(404)


def start(stack, *args, **kwargs):
    process = subprocess.Popen(args, **kwargs)

    def stop():
        if process.poll() is None:
            process.terminate()
            try:
                process.wait(timeout=4)
            except subprocess.TimeoutExpired:
                process.kill()
                process.wait(timeout=2)

    stack.callback(stop)
    return process


def http_json(url):
    with urlopen(url, timeout=4) as response:
        return json.load(response)


with ExitStack() as stack:
    temp = Path(stack.enter_context(tempfile.TemporaryDirectory(prefix="parking-e2e-")))
    binary = temp / "parking-occupancy"
    subprocess.run(["go", "build", "-p", "2", "-o", str(binary), "."], cwd=MODULE, check=True)

    fixture = ThreadingHTTPServer(("127.0.0.1", 0), Fixture)
    stack.callback(fixture.server_close)
    stack.callback(fixture.shutdown)
    threading.Thread(target=fixture.serve_forever, daemon=True).start()
    platform_url = f"http://127.0.0.1:{fixture.server_port}"
    sim_port=free_port()
    simulator = start(stack,"python3","-B",str(MODULE / "reservation-service/service.py"),env=dict(os.environ,PORT=str(sim_port),PARKING_DB=str(temp / "state.sqlite3")),stdout=subprocess.DEVNULL)
    source_url=f"http://127.0.0.1:{sim_port}"
    # Discovery is permitted only after the actual upstream returns the expected
    # inventory. Waiting for connector health alone does not prove source readiness.
    deadline = time.monotonic() + 8
    while time.monotonic() < deadline:
        if simulator.poll() is not None:
            raise RuntimeError("parking upstream exited before becoming ready")
        try:
            facilities = http_json(source_url + "/v1/parking/snapshots").get("facilities", [])
            if len(facilities) == 1 and facilities[0].get("id") == "campus-1229-parking-occupancy" and facilities[0].get("capacity") == 286:
                break
        except (OSError, ValueError):
            pass
        time.sleep(0.1)
    else:
        raise RuntimeError("parking upstream snapshot did not become ready within 8 seconds")

    broker_port = free_port()
    broker_conf = temp / "mosquitto.conf"
    broker_conf.write_text(f"listener {broker_port} 127.0.0.1\nallow_anonymous true\npersistence false\n")
    broker = start(stack, "mosquitto", "-c", str(broker_conf), stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)

    connector_addr = f"127.0.0.1:{free_port()}"
    env = {k: v for k, v in os.environ.items()
           if not k.startswith(("TP_", "MQTT_", "THINGSPANEL_", "CONNECTOR_", "SERVICE_SYNC_"))}
    env.update({"CONNECTOR_LISTEN_ADDR": connector_addr,
                "CONNECTOR_SERVICE_IDENTIFIER": "parking-occupancy",
                "CONNECTOR_INSTANCE_ID": "parking-e2e",
                "THINGSPANEL_BACKEND_URL": platform_url,
                "TP_PLUGIN_RUNTIME_TOKEN": "runtime-e2e-token",
                "TP_MQTT_BROKER": f"tcp://127.0.0.1:{broker_port}",
                "SERVICE_SYNC_INTERVAL": "5s"})
    app = start(stack, str(binary), env=env, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)

    base = "http://" + connector_addr
    for _ in range(80):
        if app.poll() is not None or broker.poll() is not None:
            raise RuntimeError("isolated service startup failed")
        try:
            if http_json(base + "/health").get("serviceIdentifier") == "parking-occupancy":
                break
        except OSError:
            time.sleep(0.1)
    else:
        raise RuntimeError("connector health endpoint did not become ready")

    voucher = json.dumps({"base_url": source_url, "api_key": "", "stale_after_seconds": 300,"enable_control":True,"management_contract":"parking-management-v1"})
    discovered = http_json(base + "/api/v1/plugin/device/list?" + urlencode({"voucher": voucher, "page": 1, "page_size": 10}))
    devices = discovered["data"]
    assert devices["total"] == 1, devices
    device = devices["list"][0]
    assert device["device_number"] == "park-campus-1229-parking-occupancy", device

    sub = start(stack, "mosquitto_sub", "-h", "127.0.0.1", "-p", str(broker_port),
                "-t", "devices/telemetry", "-C", "1", "-W", "24", "-v",
                stdout=subprocess.PIPE, stderr=subprocess.DEVNULL, text=True)
    bindings.append({"id": "parking-access-1", "tenant_id": "isolated-test", "voucher": voucher,
                     "devices": [{"id": "parking-device-1", "device_number": "tp-internal-82941",
                                  "protocol_config": device["protocol_config"],
                                  "voucher": json.dumps({"username": "parking-device-token"})}]})
    line = sub.communicate(timeout=24)[0].strip()
    topic, payload = line.split(" ", 1)
    telemetry = json.loads(payload)
    assert topic == "devices/telemetry", topic
    assert telemetry["capacity"] == 286 and telemetry["occupied"] == 173 and telemetry["available"] == 113, telemetry
    assert telemetry["anomaly"] is False and telemetry["snapshot_stale"] is False, telemetry


    def command(mid,method,params,result,expected=None):
        tele = start(stack,'mosquitto_sub','-h','127.0.0.1','-p',str(broker_port),'-t','devices/telemetry','-C','1','-W','8',stdout=subprocess.PIPE,stderr=subprocess.DEVNULL,text=True) if expected else None
        sub = start(stack,"mosquitto_sub","-h","127.0.0.1","-p",str(broker_port),"-t","devices/command/response/"+mid,"-C","1","-W","8",stdout=subprocess.PIPE,stderr=subprocess.DEVNULL,text=True)
        time.sleep(.2)
        raw=json.dumps({"method":method,"params":params})
        subprocess.run(["mosquitto_pub","-h","127.0.0.1","-p",str(broker_port),"-t","plugin/parking-occupancy/devices/command/tp-internal-82941/"+mid,"-m",raw],check=True)
        ack=json.loads(sub.communicate(timeout=10)[0]);assert ack['result']==result,ack
        if expected:
            reported=json.loads(tele.communicate(timeout=10)[0])
            for k,v in expected.items():assert reported[k]==v,(k,reported)
            snap=http_json(source_url+'/v1/parking/snapshots')['facilities'][0]
            for k,v in expected.items():assert snap[k]==v,(k,snap)
    time.sleep(1)
    command('reserve1','reserve',{'reservation_id':'test-1','spaces':3},0,{'reserved':3,'available':110})
    command('reserve2','reserve',{'reservation_id':'test-1','spaces':3},0,{'reserved':3,'available':110})
    command('reserve1','reserve',{'reservation_id':'test-1','spaces':3},1)
    command('bad','reserve',{'reservation_id':'test-2','spaces':114},1)
    command('address','reserve',{'reservation_id':'test-2','spaces':1,'url':'http://example.com'},1)
    command('cancel','cancel_reservation',{'reservation_id':'test-1'},0,{'reserved':0,'available':113})
    bindings.clear()
    time.sleep(6)
    subprocess.run(['mosquitto_pub','-h','127.0.0.1','-p',str(broker_port),'-t','plugin/parking-occupancy/devices/command/tp-internal-82941/after-unbind','-m',json.dumps({'method':'reserve','params':{'reservation_id':'test-3','spaces':1}})],check=True)
    time.sleep(.5)
    assert http_json(source_url+'/v1/parking/snapshots')['facilities'][0]['reserved']==0
    print('PASS: MQTT reserve/cancel ACK and independent readback; idempotency, duplicate, capacity, parameter and unbound rejection')
