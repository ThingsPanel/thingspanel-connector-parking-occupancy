"""MIT. Persistent parking-management-v1 adapter service using SQLite."""
from contextlib import closing
from datetime import datetime, timezone
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
import hmac
import json
import os
from pathlib import Path
import re
import sqlite3
import logging

ATOM = re.compile(r'[A-Za-z0-9_.:-]{1,100}')

class Store:
    def __init__(self, path, facility, capacity, occupied):
        if not ATOM.fullmatch(facility) or not 0 <= occupied <= capacity:
            raise ValueError('invalid facility inventory')
        self.path, self.facility = str(path), facility
        Path(path).parent.mkdir(parents=True, exist_ok=True)
        with closing(self.connect()) as db:
            db.execute('PRAGMA journal_mode=WAL')
            db.execute('CREATE TABLE IF NOT EXISTS inventory (id TEXT PRIMARY KEY, capacity INTEGER NOT NULL, occupied INTEGER NOT NULL)')
            db.execute("CREATE TABLE IF NOT EXISTS reservations (id TEXT PRIMARY KEY, spaces INTEGER NOT NULL CHECK(spaces>0), status TEXT NOT NULL CHECK(status IN ('active','cancelled')))")
            rows = db.execute('SELECT id,capacity,occupied FROM inventory').fetchall()
            if rows and rows != [(facility, capacity, occupied)]:
                raise ValueError('database inventory differs from configured inventory; use the original configuration')
            db.execute('INSERT OR IGNORE INTO inventory VALUES (?,?,?)', (facility, capacity, occupied))

    def connect(self):
        db = sqlite3.connect(self.path, timeout=10, isolation_level=None)
        try:
            db.execute('PRAGMA busy_timeout=10000')
            db.execute('PRAGMA synchronous=FULL')
            return db
        except sqlite3.Error:
            db.close()
            raise

    def execute(self, method, rid=None, spaces=None):
        db = self.connect()
        try:
            db.execute('BEGIN IMMEDIATE' if method in ('PUT', 'DELETE') else 'BEGIN')
            row = db.execute('SELECT spaces,status FROM reservations WHERE id=?', (rid,)).fetchone()
            if method == 'PUT':
                if row:
                    if row != (spaces, 'active'):
                        return 409, {'error': 'reservation id conflict'}
                else:
                    capacity, occupied = db.execute('SELECT capacity,occupied FROM inventory WHERE id=?', (self.facility,)).fetchone()
                    reserved = db.execute("SELECT COALESCE(SUM(spaces),0) FROM reservations WHERE status='active'").fetchone()[0]
                    if occupied + reserved + spaces > capacity:
                        return 409, {'error': 'insufficient availability'}
                    db.execute("INSERT INTO reservations VALUES (?,?,'active')", (rid, spaces))
                result = {'spaces': spaces, 'status': 'active'}
            elif method == 'DELETE':
                if not row:
                    return 404, {'error': 'not found'}
                db.execute("UPDATE reservations SET status='cancelled' WHERE id=?", (rid,))
                result = {'spaces': row[0], 'status': 'cancelled'}
            elif rid is not None:
                if not row:
                    return 404, {'error': 'not found'}
                result = {'spaces': row[0], 'status': row[1]}
            else:
                capacity, occupied = db.execute('SELECT capacity,occupied FROM inventory WHERE id=?', (self.facility,)).fetchone()
                reserved = db.execute("SELECT COALESCE(SUM(spaces),0) FROM reservations WHERE status='active'").fetchone()[0]
                result = {'facilities': [{'id': self.facility, 'name': '停车管理适配服务', 'capacity': capacity,
                          'occupied': occupied, 'reserved': reserved, 'available': capacity-occupied-reserved,
                          'observed_at': datetime.now(timezone.utc).isoformat(), 'status': 'open'}]}
            db.commit()
            return 200, result
        finally:
            db.close()  # Uncommitted conflict/error paths roll back.

class Handler(BaseHTTPRequestHandler):
    def log_message(self, *_args):
        pass

    def reply(self, status, obj):
        data = json.dumps(obj).encode()
        self.send_response(status)
        self.send_header('Content-Type', 'application/json')
        self.send_header('Content-Length', str(len(data)))
        self.end_headers()
        self.wfile.write(data)

    def dispatch(self):
        if self.server.token and not hmac.compare_digest(self.headers.get('Authorization', ''), 'Bearer '+self.server.token):
            return self.reply(401, {'error': 'unauthorized'})
        prefix = '/v1/parking/management/facilities/'+self.server.store.facility+'/reservations/'
        rid = self.path[len(prefix):] if self.path.startswith(prefix) else None
        if not (self.command == 'GET' and self.path == '/v1/parking/snapshots') and not (rid and ATOM.fullmatch(rid)):
            return self.reply(404, {'error': 'unknown resource'})
        spaces = None
        if self.command == 'PUT':
            try:
                size = int(self.headers.get('Content-Length', '0'))
                if not 0 < size <= 4096:
                    raise ValueError()
                data = json.loads(self.rfile.read(size))
                spaces = data['spaces']
                if set(data) != {'spaces'} or type(spaces) is not int or not 1 <= spaces <= 1000:
                    raise ValueError()
            except (ValueError, KeyError, TypeError):
                return self.reply(400, {'error': 'invalid request'})
        try:
            self.reply(*self.server.store.execute(self.command, rid, spaces))
        except sqlite3.Error as error:
            # Fixed SQLite category/code only, no SQL, URL, keys or request body.
            logging.warning("parking_storage_failure operation=%s category=%s code=%s", self.command, getattr(error,"sqlite_errorname","SQLITE_ERROR"),getattr(error,"sqlite_errorcode",0))
            self.reply(503, {'error': 'storage unavailable; read back before retrying', 'category': getattr(error,"sqlite_errorname","SQLITE_ERROR"), 'code':getattr(error,"sqlite_errorcode",0)})

    do_GET = dispatch
    do_PUT = dispatch
    do_DELETE = dispatch


def main():
    store = Store(os.environ.get('PARKING_DB', '/tmp/parking-management/state.sqlite3'),
                  os.environ.get('FACILITY_ID', 'campus-1229-parking-occupancy'),
                  int(os.environ.get('CAPACITY', '286')), int(os.environ.get('OCCUPIED', '173')))
    server = ThreadingHTTPServer(('0.0.0.0', int(os.environ.get('PORT', '8080'))), Handler)
    server.store, server.token = store, os.environ.get('PARKING_API_KEY', '')
    server.serve_forever()

if __name__ == '__main__':
    main()
