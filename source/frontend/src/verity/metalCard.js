import { LOGO_GEOMETRY, LOGO_PATHS } from "./logo";
import { Scene as zi, SphereGeometry as Ns, Color as Vt, Float32BufferAttribute as _e, Mesh as Me, MeshBasicMaterial as Hn, BackSide as Ce, DoubleSide as Je, PlaneGeometry as Xn, PMREMGenerator as $i, Shape as Vi, ExtrudeGeometry as Ls, MathUtils as gi } from "three";
import * as THREE from "three";
import { mergeGeometries as zh, mergeVertices as kh, toCreasedNormals as Gh } from "three/addons/utils/BufferGeometryUtils.js";
import { stepCardSpring } from "./cardMotion";

// Ports the supplied Verity design's geometry, studio lighting and embossed card textures.
function _0(i, t) {
  let e = new zi(), n = new Ns(20, 64, 32), s = [], r = n.attributes.position, a = new Vt("#0c0f14"), o = new Vt("#c3c7cd"), c = new Vt("#2a2e35"), l = new Vt();
  for (let u = 0; u < r.count; u++) {
    let m = r.getY(u) / 20;
    m > 0 ? l.copy(o).lerp(a, Math.min(1, m / 0.7)) : l.copy(o).lerp(c, Math.pow(Math.min(1, -m / 0.18), 0.7)), s.push(l.r, l.g, l.b);
  }
  n.setAttribute("color", new _e(s, 3)), e.add(new Me(n, new Hn({ vertexColors: true, side: Ce })));
  let h = (u, m, M, g, p) => {
    let S = new Me(new Xn(u, m), new Hn({ color: new Vt(M).multiplyScalar(g), side: Je }));
    S.position.set(...p), S.lookAt(0, 0, 0), e.add(S);
  };
  h(16, 5, "#e6e8eb", 2.3, [0, 11, 4]), h(7, 9, "#dfe2e6", 1.9, [-7, 4, 10]), h(2, 16, "#e2e4e8", 2.5, [-11, 0, 0]), h(1.6, 14, "#d9dce1", 2, [10, 2, 6]), h(9, 7, t, 0.35, [8, -4, -6]), h(8, 4, "#9a9fa7", 1.1, [5, -6, 9]), h(4, 4, "#eceef1", 2.6, [3, 6, 12]), h(11, 3.5, "#c9ccd1", 0.6, [-4, -5.5, 13]);
  let f = new $i(i), d = f.fromScene(e, 0.02);
  return f.dispose(), e.traverse((u) => {
    u.geometry && u.geometry.dispose(), u.material && u.material.dispose();
  }), d;
}
const v0 = LOGO_GEOMETRY;
function y0(i, t, e, n, s) {
  let r = n[0] - e[0], a = n[1] - e[1], o = s[0] - e[0], c = s[1] - e[1], l = i - e[0], h = t - e[1], f = r * c - o * a || 1e-9, d = (p) => Math.max(0, Math.min(1, p)), u = (l * c - o * h) / f, m = (r * h - l * a) / f, M = 1 - u - m, g = d(M) + d(u) + d(m) || 1;
  return [d(M) / g, d(u) / g, d(m) / g];
}
function Vh(i, t, e, n, s) {
  let r = t / i.h, a = [];
  for (let c of i.facets) {
    let l = new Vi();
    c.p.forEach(([u, m], M) => M ? l.lineTo(u, -m) : l.moveTo(u, -m)), l.closePath();
    let h = s * i.h, f = s * 1.4 * i.h, d = new Ls(l, { depth: e / r, curveSegments: 1, steps: 1, bevelEnabled: true, bevelThickness: f, bevelSize: h, bevelOffset: -h, bevelSegments: 5 });
    if (d.deleteAttribute("normal"), d.deleteAttribute("uv"), c.p.length === 3 && c.r.some(Boolean)) {
      let u = d.attributes.position, m = c.p.map(([g, p]) => [g, -p]), M = e / r;
      for (let g = 0; g < u.count; g++) {
        let [p, S, A] = y0(u.getX(g), u.getY(g), m[0], m[1], m[2]), v = p * c.r[0] + S * c.r[1] + A * c.r[2], w = u.getZ(g), E = Math.max(0, Math.min(1, w / M));
        u.setZ(g, w + E * (n / r) * v);
      }
    }
    d.translate(-i.w / 2, i.h / 2, f), d.scale(r, r, r), a.push(d);
  }
  let o = zh(a);
  return o = kh(o, 1e-4), Gh(o, gi.degToRad(32));
}
function faceMetal() {
  return new THREE.MeshPhysicalMaterial({ color: "#e1e4e8", metalness: 1, roughness: 0.15, envMapIntensity: 1.1, clearcoat: 0.25, clearcoatRoughness: 0.12, iridescence: 0.06, iridescenceIOR: 1.8, iridescenceThicknessMinimum: 180, iridescenceThicknessMaximum: 520 });
}
// Paints the reference's cropped chrome mark using the card's studio lighting.
export function paintMetalLogo(canvas) {
  const w = 400, h = 260;
  const r = renderer(w, h, 1);
  const scene = new THREE.Scene();
  const env = _0(r, "#066aff");
  const geometry = createLogoGeometry(1.54);
  const material = faceMetal();
  try {
    r.toneMappingExposure = 1.35;
    scene.environment = env.texture;
    scene.environmentRotation.set(.12, -.55, 0);
    geometry.center();
    const mesh = new THREE.Mesh(geometry, material);
    mesh.rotation.set(.1, -.32, 0);
    scene.add(mesh);
    const camera = new THREE.PerspectiveCamera(22, w / h, .1, 50);
    camera.position.set(0, 0, 4.45);
    camera.lookAt(0, 0, 0);
    r.render(scene, camera);
    const temp = document.createElement("canvas");
    temp.width = w; temp.height = h;
    const ctx = temp.getContext("2d");
    ctx.drawImage(r.domElement, 0, 0);
    const pixels = ctx.getImageData(0, 0, w, h).data;
    let left = w, top = h, right = 0, bottom = 0;
    for (let y = 0; y < h; y++) for (let x = 0; x < w; x++) {
      if (pixels[(y * w + x) * 4 + 3] > 8) {
        left = Math.min(left, x); right = Math.max(right, x);
        top = Math.min(top, y); bottom = Math.max(bottom, y);
      }
    }
    if (right <= left) throw new Error("Empty logo render");
    canvas.width = right - left + 3; canvas.height = bottom - top + 3;
    canvas.getContext("2d").drawImage(temp, left - 1, top - 1, canvas.width, canvas.height, 0, 0, canvas.width, canvas.height);
  } finally {
    geometry.dispose(); material.dispose(); env.dispose(); r.dispose(); r.forceContextLoss();
  }
}

function bodyMetal() {
  return new THREE.MeshPhysicalMaterial({ color: "#dde1e6", metalness: 1, roughness: 0.42, envMapIntensity: 1.3, clearcoat: 0.2, clearcoatRoughness: 0.2, iridescence: 0.04, iridescenceIOR: 1.8, iridescenceThicknessMinimum: 180, iridescenceThicknessMaximum: 520 });
}
function renderer(w, h, dpr) {
  var r = new THREE.WebGLRenderer({ antialias: true, alpha: true, preserveDrawingBuffer: false, powerPreference: "high-performance" });
  r.setPixelRatio(dpr);
  r.setSize(w, h, false);
  r.toneMapping = THREE.ACESFilmicToneMapping;
  r.toneMappingExposure = 1;
  r.outputColorSpace = THREE.SRGBColorSpace;
  r.setClearColor(0, 0);
  return r;
}
export function createLogoGeometry(size) {
  return Vh(v0, size, 0.022 * 1.4, 0.03 * 1.4, 0.012);
}
function roundRect(w, h, r) {
  var s = new THREE.Shape(), x = -w / 2, y = -h / 2;
  s.moveTo(x + r, y);
  s.lineTo(x + w - r, y);
  s.quadraticCurveTo(x + w, y, x + w, y + r);
  s.lineTo(x + w, y + h - r);
  s.quadraticCurveTo(x + w, y + h, x + w - r, y + h);
  s.lineTo(x + r, y + h);
  s.quadraticCurveTo(x, y + h, x, y + h - r);
  s.lineTo(x, y + r);
  s.quadraticCurveTo(x, y, x + r, y);
  return s;
}
function inkTex(cv) {
  var t = new THREE.CanvasTexture(cv);
  t.colorSpace = THREE.SRGBColorSpace;
  t.anisotropy = 8;
  t.needsUpdate = true;
  return t;
}
function mountMetalCard(host, cvWrap, initialDetails, onFailure) {
  let details = initialDetails;
  let disposed = false;
  const motion = window.matchMedia("(prefers-reduced-motion: reduce)");
  var CW = cvWrap.clientWidth || 220, CH = cvWrap.clientHeight || 150, dpr = Math.min(2, window.devicePixelRatio || 1), r;
  r = renderer(CW, CH, dpr);
  var cv = r.domElement;
  cv.style.cssText = "width:100%;height:100%;display:block";
  cvWrap.appendChild(cv);
  var sc = new THREE.Scene(), env = _0(r, "#9ea3ab");
  sc.environment = env.texture;
  var cam = new THREE.PerspectiveCamera(28, CW / CH, 0.1, 50);
  cam.position.set(0, 0, 5.7);
  cam.lookAt(0, 0, 0);
  var Wc = 3.37, Hc = 2.125, D = 0.05, BT = 0.025;
  var body = new THREE.ExtrudeGeometry(roundRect(Wc, Hc, 0.16), { depth: D, bevelEnabled: true, bevelThickness: BT, bevelSize: 0.022, bevelOffset: -0.022, bevelSegments: 4, curveSegments: 10 });
  body.translate(0, 0, -D / 2);
  var card = new THREE.Group(), tilt = new THREE.Group();
  tilt.add(card);
  sc.add(tilt);
  var plate = bodyMetal();
  card.add(new THREE.Mesh(body, plate));
  var zF = D / 2 + BT + 2e-3;
  var FW = 1024, FH = Math.round(1024 * Hc / Wc), fcv = document.createElement("canvas");
  fcv.width = FW * 2;
  fcv.height = FH * 2;
  var ftex = inkTex(fcv), front = new THREE.Mesh(new THREE.PlaneGeometry(Wc, Hc), new THREE.MeshBasicMaterial({ map: ftex, transparent: true, depthWrite: false, toneMapped: false }));
  front.position.z = zF;
  card.add(front);
  var lg = createLogoGeometry(1.02);
  lg.computeBoundingBox();
  var c = new THREE.Vector3();
  lg.boundingBox.getCenter(c);
  lg.translate(-c.x, -c.y, -lg.boundingBox.min.z);
  var logo = new THREE.Mesh(lg, faceMetal());
  logo.rotation.x = Math.PI;
  logo.position.set(0, -0.2, -zF + 1e-3);
  card.add(logo);
  var bcv = document.createElement("canvas");
  bcv.width = 1024;
  bcv.height = FH;
  var bx = bcv.getContext("2d");
  bx.font = "600 44px Archivo, system-ui, sans-serif";
  bx.textAlign = "center";
  bx.textBaseline = "middle";
  if ("letterSpacing" in bx) bx.letterSpacing = "18px";
  bx.fillStyle = "rgba(255,255,255,.35)";
  bx.fillText("VERITY", 512 + 9, FH * 0.885 + 2);
  bx.fillStyle = "rgba(14,17,22,.78)";
  bx.fillText("VERITY", 512 + 9, FH * 0.885);
  var back = new THREE.Mesh(new THREE.PlaneGeometry(Wc, Hc), new THREE.MeshBasicMaterial({ map: inkTex(bcv), transparent: true, depthWrite: false, toneMapped: false }));
  back.rotation.x = Math.PI;
  back.position.z = -zF;
  card.add(back);
  function v(id) {
    return details[id] || "\u2014";
  }
  function emb(x, str, X, Y, font, align, sp, size) {
    x.font = font;
    if ("letterSpacing" in x) x.letterSpacing = sp || "0px";
    x.textAlign = align || "left";
    x.textBaseline = "alphabetic";
    var d = Math.max(1, (size || 40) / 34);
    x.fillStyle = "rgba(255,255,255,.55)";
    x.fillText(str, X + d, Y + d);
    x.fillStyle = "rgba(20,23,28,.32)";
    x.fillText(str, X - d * 0.8, Y - d * 0.8);
    x.fillStyle = "rgba(92,98,108,.58)";
    x.fillText(str, X, Y);
    if ("letterSpacing" in x) x.letterSpacing = "0px";
  }
  function debossPath(x, paths, X, Y, h) {
    var k = h / 127, d = 1.6;
    function draw(dx, dy, col) {
      x.save();
      x.translate(X + dx, Y + dy);
      x.scale(k, k);
      x.translate(0, -7);
      x.fillStyle = col;
      paths.forEach(function(p) {
        x.fill(new Path2D(p));
      });
      x.restore();
    }
    draw(d, d, "rgba(255,255,255,.55)");
    draw(-d * 0.8, -d * 0.8, "rgba(20,23,28,.32)");
    draw(0, 0, "rgba(92,98,108,.58)");
  }
  var LOGOP = LOGO_PATHS;
  function chip(x, X, Y, w, h) {
    x.save();
    x.beginPath();
    x.roundRect ? x.roundRect(X, Y, w, h, 16) : x.rect(X, Y, w, h);
    x.clip();
    var g = x.createLinearGradient(X, Y, X + w, Y + h);
    g.addColorStop(0, "rgba(168,174,183,.75)");
    g.addColorStop(1, "rgba(206,210,216,.75)");
    x.fillStyle = g;
    x.fillRect(X, Y, w, h);
    x.shadowColor = "rgba(15,18,24,.45)";
    x.shadowBlur = 6;
    x.shadowOffsetX = 2;
    x.shadowOffsetY = 2;
    x.lineWidth = 6;
    x.strokeStyle = "rgba(15,18,24,.35)";
    x.beginPath();
    x.roundRect ? x.roundRect(X - 3, Y - 3, w + 6, h + 6, 18) : x.rect(X - 3, Y - 3, w + 6, h + 6);
    x.stroke();
    x.restore();
    x.strokeStyle = "rgba(60,65,74,.32)";
    x.lineWidth = 2;
    x.beginPath();
    x.moveTo(X, Y + h * 0.36);
    x.lineTo(X + w * 0.32, Y + h * 0.36);
    x.moveTo(X, Y + h * 0.64);
    x.lineTo(X + w * 0.32, Y + h * 0.64);
    x.moveTo(X + w, Y + h * 0.36);
    x.lineTo(X + w * 0.68, Y + h * 0.36);
    x.moveTo(X + w, Y + h * 0.64);
    x.lineTo(X + w * 0.68, Y + h * 0.64);
    x.moveTo(X + w * 0.32, Y);
    x.lineTo(X + w * 0.32, Y + h);
    x.moveTo(X + w * 0.68, Y);
    x.lineTo(X + w * 0.68, Y + h);
    x.stroke();
    x.strokeStyle = "rgba(255,255,255,.5)";
    x.lineWidth = 1.5;
    x.beginPath();
    x.moveTo(X + 12, Y + h + 1);
    x.lineTo(X + w - 12, Y + h + 1);
    x.moveTo(X + w + 1, Y + 12);
    x.lineTo(X + w + 1, Y + h - 12);
    x.stroke();
  }
  function paintFront() {
    var x = fcv.getContext("2d");
    x.setTransform(1, 0, 0, 1, 0, 0);
    x.clearRect(0, 0, fcv.width, fcv.height);
    x.setTransform(2, 0, 0, 2, 0, 0);
    var SANS = "Archivo, system-ui, sans-serif", MONO = "ui-monospace, SFMono-Regular, Menlo, monospace", P = 70;
    var model = details.model, net = v("blkNet");
    var name = "VERITY USER";
    emb(x, "Verity", P, 128, "600 74px " + SANS, "left", "-1px", 74);
    chip(x, P + 4, 186, 132, 100);
    emb(x, "BLOCK", P, FH - 206, "700 28px " + SANS, "left", "5px", 28);
    emb(x, v("blkV"), P, FH - 154, "600 50px " + MONO, "left", "0px", 50);
    emb(x, "MODEL", P + 350, FH - 206, "700 28px " + SANS, "left", "5px", 28);
    emb(x, model.replace(/\s*·\s*/, " ").toUpperCase(), P + 350, FH - 156, "700 34px " + SANS, "left", "1px", 34);
    emb(x, name + "  \xB7  " + net.toUpperCase(), P, FH - 70, "700 38px " + SANS, "left", "4px", 38);
    debossPath(x, LOGOP, 1024 - P - 132, FH - 150, 84);
    ftex.needsUpdate = true;
  }
  document.fonts.ready.then(() => {
    if (!disposed) {
      paintFront();
      kick();
    }
  });
  paintFront();
  var flip = Math.PI, flipT = Math.PI, ptr = { x: 0, y: 0 }, sm = { x: 0, y: 0 }, t0 = performance.now(), raf = 0, vis = true;
  var vel = 0, lastNow = 0;
  function frame(now) {
    raf = 0;
    if (disposed) return;
    var t = motion.matches ? 0 : (now - t0) / 1e3;
    var el = lastNow ? (now - lastNow) / 1e3 : 1 / 60;
    lastNow = now;
    const spring = stepCardSpring({ angle: flip, velocity: vel }, flipT, el);
    flip = spring.angle;
    vel = spring.velocity;
    if (motion.matches) {
      flip = flipT;
      vel = 0;
      sm.x = sm.y = 0;
    } else {
      sm.x += (ptr.x - sm.x) * 0.08;
      sm.y += (ptr.y - sm.y) * 0.08;
    }
    card.rotation.x = flip;
    card.rotation.z = Math.sin(flip) * 0.06;
    tilt.rotation.y = sm.x * 0.22 + Math.sin(t * 0.6) * 0.02;
    tilt.rotation.x = sm.y * 0.16;
    sc.environmentRotation.set(sm.y * 0.25, sm.x * 0.5 + t * 0.05, 0);
    r.render(sc, cam);
    if (vis && !document.hidden && !motion.matches) raf = requestAnimationFrame(frame);
  }
  function kick() {
    if (!disposed && !raf && vis && !document.hidden) raf = requestAnimationFrame(frame);
  }
  const intersection = new IntersectionObserver((entries) => {
    vis = entries[0].isIntersecting;
    if (!vis) {
      cancelAnimationFrame(raf);
      raf = 0;
    } else kick();
  });
  intersection.observe(host);
  const visibility = () => {
    if (document.hidden) {
      cancelAnimationFrame(raf);
      raf = 0;
      lastNow = 0;
    } else kick();
  };
  document.addEventListener("visibilitychange", visibility);
  const resize = new ResizeObserver(() => {
    const w = cvWrap.clientWidth, h = cvWrap.clientHeight;
    if (!w || !h) return;
    r.setSize(w, h, false);
    cam.aspect = w / h;
    cam.updateProjectionMatrix();
    kick();
  });
  resize.observe(cvWrap);
  const lost = (event) => {
    event.preventDefault();
    onFailure();
  };
  cv.addEventListener("webglcontextlost", lost);
  motion.addEventListener("change", kick);
  kick();
  return {
    setFace(front2) {
      flipT = front2 ? 0 : Math.PI;
      kick();
    },
    setPointer(x, y) {
      ptr.x = x;
      ptr.y = y;
      kick();
    },
    update(next) {
      details = next;
      paintFront();
      kick();
    },
    destroy() {
      if (disposed) return;
      disposed = true;
      cancelAnimationFrame(raf);
      intersection.disconnect();
      resize.disconnect();
      document.removeEventListener("visibilitychange", visibility);
      motion.removeEventListener("change", kick);
      cv.removeEventListener("webglcontextlost", lost);
      const textures = /* @__PURE__ */ new Set();
      sc.traverse((object) => {
        object.geometry?.dispose();
        if (object.material) {
          if (object.material.map) textures.add(object.material.map);
          object.material.dispose();
        }
      });
      textures.forEach((texture) => texture.dispose());
      env.dispose();
      r.dispose();
      r.forceContextLoss();
      cv.remove();
    }
  };
}
export {
  mountMetalCard
};
