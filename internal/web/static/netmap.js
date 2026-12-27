// Draws the network map of the Devices view (netmapSec in app.js). Mermaid
// writes inline styles, which the dashboard's policy forbids, so it runs here:
// a hidden frame with a policy of its own (netmapCSP in web.go). The page
// gets the drawing back as an SVG image, which can run nothing.
'use strict';
(() => {
  const send = (msg) => parent.postMessage(msg, location.origin);
  let n = 0;
  let queue = Promise.resolve();

  async function draw({ source, config }) {
    mermaid.initialize({ startOnLoad: false, securityLevel: 'strict', htmlLabels: false, theme: 'base', ...config });
    const { svg } = await mermaid.render('netmap' + ++n, source);
    const el = new DOMParser().parseFromString(svg, 'text/html').querySelector('svg');
    // An image needs a size of its own: the drawing's.
    const [, , width, height] = el.getAttribute('viewBox').split(/[\s,]+/).map(Number);
    el.setAttribute('width', width);
    el.setAttribute('height', height);
    el.removeAttribute('style');
    const url = 'data:image/svg+xml;charset=utf-8,' + encodeURIComponent(new XMLSerializer().serializeToString(el));
    return { url, width: Math.ceil(width), height: Math.ceil(height) };
  }

  addEventListener('message', (ev) => {
    if (ev.source !== parent || ev.origin !== location.origin || !ev.data || ev.data.type !== 'netmap') return;
    const { key } = ev.data;
    queue = queue.then(() => draw(ev.data))
      .then((out) => send({ type: 'netmap', key, ...out }))
      .catch((e) => send({ type: 'netmap', key, error: String((e && e.message) || e) }));
  });
  send({ type: 'netmap-ready' });
})();
