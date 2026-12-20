#!/usr/bin/env python3
# Bootbeam: screen and input for a GNOME Wayland live session.
#
# The Bootbeam helper starts this as the desktop user. It asks GNOME's own
# compositor (Mutter) for a screen-cast session linked to a remote-input
# session, which needs no permission prompt for a program in the user's own
# session, and lets GStreamer's PipeWire source write the frames as JPEG files.
# Commands (one JSON object per line) arrive on stdin; events leave on stdout.
#
# usage: gnome_helper.py <frame directory>
import json, os, shutil, signal, subprocess, sys

try:
    import gi
    gi.require_version('Gio', '2.0')
    from gi.repository import Gio, GLib
except Exception as e:  # python3 without PyGObject
    print(json.dumps({'event': 'error', 'msg': 'python3 has no PyGObject: %s' % e}), flush=True)
    sys.exit(1)

D_RD = 'org.gnome.Mutter.RemoteDesktop'
D_SC = 'org.gnome.Mutter.ScreenCast'
BTN = {'left': 0x110, 'right': 0x111, 'middle': 0x112}


def emit(**kw):
    print(json.dumps(kw), flush=True)


def jpeg_size(path):
    """Width and height from the first start-of-frame marker, or None."""
    try:
        with open(path, 'rb') as f:
            d = f.read(65536)
    except OSError:
        return None
    if d[:2] != b'\xff\xd8':
        return None
    i = 2
    while i + 9 < len(d):
        if d[i] != 0xff:
            i += 1
            continue
        m = d[i + 1]
        if m in (0xd8, 0x01) or 0xd0 <= m <= 0xd7:
            i += 2
            continue
        n = int.from_bytes(d[i + 2:i + 4], 'big')
        if m in (0xc0, 0xc1, 0xc2, 0xc3, 0xc5, 0xc6, 0xc7, 0xc9, 0xca, 0xcb, 0xcd, 0xce, 0xcf):
            return int.from_bytes(d[i + 7:i + 9], 'big'), int.from_bytes(d[i + 5:i + 7], 'big')
        i += 2 + n
    return None


class Session:
    def __init__(self, frames):
        self.frames = frames
        self.bus = Gio.bus_get_sync(Gio.BusType.SESSION, None)
        self.loop = GLib.MainLoop()
        self.rd = self.stream = self.gst = None
        self.node = None
        self.size = None
        self.buf = b''
        self.waited = 0

    def call(self, dest, path, iface, method, params=None, reply=None):
        return self.bus.call_sync(dest, path, iface, method, params,
                                  GLib.VariantType(reply) if reply else None,
                                  Gio.DBusCallFlags.NONE, 8000, None)

    def start(self):
        c = self.call
        self.rd = c(D_RD, '/org/gnome/Mutter/RemoteDesktop', D_RD, 'CreateSession', None, '(o)').unpack()[0]
        sid = c(D_RD, self.rd, 'org.freedesktop.DBus.Properties', 'Get',
                GLib.Variant('(ss)', (D_RD + '.Session', 'SessionId')), '(v)').unpack()[0]
        sc = c(D_SC, '/org/gnome/Mutter/ScreenCast', D_SC, 'CreateSession',
               GLib.Variant('(a{sv})', ({'remote-desktop-session-id': GLib.Variant('s', sid)},)), '(o)').unpack()[0]
        self.stream = c(D_SC, sc, D_SC + '.Session', 'RecordMonitor',
                        GLib.Variant('(sa{sv})', ('', {'cursor-mode': GLib.Variant('u', 1)})), '(o)').unpack()[0]

        def on_sig(conn, sender, path, iface, name, params, *a):
            if name == 'PipeWireStreamAdded':
                self.node = params.unpack()[0]
                self.loop.quit()
        self.bus.signal_subscribe(D_SC, D_SC + '.Stream', 'PipeWireStreamAdded', self.stream, None,
                                  Gio.DBusSignalFlags.NONE, on_sig)
        c(D_RD, self.rd, D_RD + '.Session', 'Start')
        GLib.timeout_add_seconds(10, self.loop.quit)
        self.loop.run()
        if self.node is None:
            raise RuntimeError('GNOME gave no screen stream')
        shutil.rmtree(self.frames, ignore_errors=True)
        os.makedirs(self.frames, exist_ok=True)
        # About two pictures a second; keepalive repeats the last picture while
        # the screen is still, so a quiet desktop does not stop the flow.
        self.gst = subprocess.Popen(
            ['gst-launch-1.0', '-q', 'pipewiresrc', 'path=%d' % self.node, 'keepalive-time=500', '!',
             'videoconvert', '!', 'videorate', 'drop-only=true', 'max-rate=2', '!', 'jpegenc', 'quality=55', '!',
             'multifilesink', 'location=' + os.path.join(self.frames, 'f%05d.jpg'), 'max-files=6'],
            stdin=subprocess.DEVNULL, stdout=subprocess.DEVNULL,
            stderr=open(os.path.join(self.frames, 'gst.log'), 'wb'))

    def tick(self):
        self.waited += 1
        if self.gst.poll() is not None:
            emit(event='error', msg='gst-launch stopped (exit %s)' % self.gst.returncode)
            self.loop.quit()
            return False
        if self.size is None:
            for n in sorted(os.listdir(self.frames)):
                if n.endswith('.jpg'):
                    sz = jpeg_size(os.path.join(self.frames, n))
                    if sz:
                        self.size = sz
                        emit(event='ready', w=sz[0], h=sz[1])
                        break
            else:
                if self.waited > 60:
                    emit(event='error', msg='no frames from the screen stream')
                    self.loop.quit()
                    return False
        return True

    def notify(self, method, sig, *args):
        self.call(D_RD, self.rd, D_RD + '.Session', method, GLib.Variant(sig, args))

    def handle(self, cmd):
        op = cmd.get('op')
        try:
            if op == 'move':
                self.notify('NotifyPointerMotionAbsolute', '(sdd)', self.stream, float(cmd['x']), float(cmd['y']))
            elif op == 'button':
                self.notify('NotifyPointerButton', '(ib)', BTN.get(cmd.get('button', 'left'), 0x110), bool(cmd['down']))
            elif op == 'axis':
                self.notify('NotifyPointerAxisDiscrete', '(ui)', 0, int(cmd['steps']))
            elif op == 'key':
                self.notify('NotifyKeyboardKeysym', '(ub)', int(cmd['keysym']), bool(cmd['down']))
        except GLib.Error as e:
            emit(event='input-error', op=op, msg=e.message)

    def on_stdin(self, fd, cond):
        if cond & GLib.IO_IN:
            chunk = os.read(fd, 65536)
            if not chunk:
                self.loop.quit()
                return False
            self.buf += chunk
            while b'\n' in self.buf:
                line, self.buf = self.buf.split(b'\n', 1)
                if line.strip():
                    try:
                        self.handle(json.loads(line))
                    except ValueError:
                        pass
        if cond & (GLib.IO_HUP | GLib.IO_ERR):
            self.loop.quit()
            return False
        return True

    def run(self):
        self.loop = GLib.MainLoop()
        GLib.timeout_add(500, self.tick)
        GLib.io_add_watch(sys.stdin.fileno(), GLib.PRIORITY_DEFAULT, GLib.IO_IN | GLib.IO_HUP | GLib.IO_ERR, self.on_stdin)
        GLib.unix_signal_add(GLib.PRIORITY_DEFAULT, signal.SIGTERM, lambda *a: self.loop.quit() or False)
        self.loop.run()

    def close(self):
        if self.gst and self.gst.poll() is None:
            self.gst.terminate()
            try:
                self.gst.wait(3)
            except Exception:
                self.gst.kill()
        try:
            self.call(D_RD, self.rd, D_RD + '.Session', 'Stop')
        except Exception:
            pass


def main():
    s = None
    try:
        s = Session(sys.argv[1])
        s.start()
        s.run()
    except GLib.Error as e:
        emit(event='error', msg=e.message)
        return 3
    except Exception as e:
        emit(event='error', msg=str(e))
        return 2
    finally:
        if s:
            s.close()
    return 0


if __name__ == '__main__':
    sys.exit(main())
