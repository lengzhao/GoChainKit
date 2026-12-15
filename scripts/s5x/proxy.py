# Toggleable TCP proxy: listen 127.0.0.1:(port+10000) -> 127.0.0.1:port for
# each port given. While the file DOWN exists, new connections are closed at
# once and open ones are dropped.
import asyncio, os, sys
DOWN = sys.argv[1]
ports = [int(p) for p in sys.argv[2:]]
conns = set()

async def pipe(r, w):
    try:
        while not os.path.exists(DOWN):
            data = await r.read(65536)
            if not data:
                break
            w.write(data)
            await w.drain()
    except Exception:
        pass
    finally:
        try:
            w.close()
        except Exception:
            pass

async def handle(r, w, port):
    if os.path.exists(DOWN):
        w.close()
        return
    try:
        ur, uw = await asyncio.open_connection("127.0.0.1", port)
    except Exception:
        w.close()
        return
    pair = (w, uw)
    conns.add(pair)
    try:
        await asyncio.gather(pipe(r, uw), pipe(ur, w))
    finally:
        conns.discard(pair)

async def reaper():
    while True:
        if os.path.exists(DOWN):
            for a, b in list(conns):
                for x in (a, b):
                    try:
                        x.close()
                    except Exception:
                        pass
        await asyncio.sleep(0.2)

async def main():
    for p in ports:
        await asyncio.start_server(lambda r, w, p=p: handle(r, w, p), "127.0.0.1", p + 10000)
    await reaper()

asyncio.run(main())
