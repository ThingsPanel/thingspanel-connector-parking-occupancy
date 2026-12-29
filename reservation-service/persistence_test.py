"""HTTP process tests for persistence, concurrency and idempotency. MIT."""
from concurrent.futures import ThreadPoolExecutor
from contextlib import ExitStack
import json, os, socket, subprocess, tempfile, time
from pathlib import Path
from urllib.request import Request, urlopen
from urllib.error import HTTPError, URLError

SERVICE=Path(__file__).with_name('service.py')
def main():
 with tempfile.TemporaryDirectory(prefix='parking-persistence-') as tmp:
  with socket.socket() as sock:
   sock.bind(('127.0.0.1',0));port=sock.getsockname()[1]
  base=f'http://127.0.0.1:{port}'
  env=dict(os.environ,PORT=str(port),PARKING_DB=str(Path(tmp)/'data.sqlite3'),CAPACITY='10',OCCUPIED='3',PARKING_API_KEY='test-only')
  process=None
  def request(method,path,body=None,key='test-only'):
   try:
    with urlopen(Request(base+path,data=json.dumps(body).encode() if body is not None else None,method=method,headers={'Authorization':'Bearer '+key,'Content-Type':'application/json'}),timeout=15) as r:return r.status,json.load(r)
   except HTTPError as err:return err.code,json.load(err)
  def stop():
   nonlocal process
   if process and process.poll() is None:process.kill();process.wait(timeout=5)
  def boot():
   nonlocal process
   process=subprocess.Popen(['python3','-B',str(SERVICE)],env=env,stdout=subprocess.DEVNULL,stderr=subprocess.DEVNULL)
   for _ in range(100):
    if process.poll() is not None:raise AssertionError('service exited')
    try:
     if request('GET','/v1/parking/snapshots')[0]==200:return
    except (OSError,URLError):pass
    time.sleep(.05)
   raise AssertionError('service startup timeout')
  root='/v1/parking/management/facilities/campus-1229-parking-occupancy/reservations/'
  try:
   boot()
   assert request('PUT',root+'denied',{'spaces':1},key='wrong')[0]==401
   def reserve_and_immediate_read(i):
    result=request('PUT',root+f'r{i}',{'spaces':1})
    if result[0]==200:
     assert request('GET',root+f'r{i}')[1]=={'spaces':1,'status':'active'}
    return result
   with ThreadPoolExecutor(max_workers=20) as pool:
    replies=list(pool.map(reserve_and_immediate_read,range(20)))
   assert sum(code==200 for code,_ in replies)==7,replies
   active=[f'r{i}' for i,(code,_) in enumerate(replies) if code==200]
   assert request('GET','/v1/parking/snapshots')[1]['facilities'][0]['available']==0
   stop();boot()  # Abrupt process restart with the same volume.
   assert request('GET',root+active[0])[1]=={'spaces':1,'status':'active'}
   with ThreadPoolExecutor(max_workers=10) as pool:
    assert all(x[0]==200 for x in pool.map(lambda _:request('PUT',root+active[0],{'spaces':1}),range(10)))
   assert request('PUT',root+active[0],{'spaces':2})[0]==409
   assert request('DELETE',root+active[0])[0]==200
   stop();boot()
   assert request('GET',root+active[0])[1]['status']=='cancelled'
   assert request('DELETE',root+active[0])[0]==200
   assert request('PUT',root+active[0],{'spaces':1})[0]==409
   assert request('GET','/v1/parking/snapshots')[1]['facilities'][0]['available']==1
   assert request('PUT',root+'replacement',{'spaces':1})[0]==200
   stop();boot()
   assert request('GET',root+'replacement')[1]['status']=='active'
   assert request('GET','/v1/parking/snapshots')[1]['facilities'][0]['available']==0
   print('PASS: 20 concurrent requests fill exactly 7 free spaces; authenticated requests; duplicate/conflict; abrupt restart preserves reservations, cancellation and capacity')
  finally:stop()
if __name__=='__main__':main()
