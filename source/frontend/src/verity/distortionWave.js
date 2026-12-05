// distortion-waves 0.1.0 — Jakub Antalik / Libraries.dev, MIT.
// Reference renderer and controller; HTML capture and React wrapper removed.
var DW = (() => {
  var pt = Object.defineProperty;
  var be = Object.getOwnPropertyDescriptor;
  var ye = Object.getOwnPropertyNames;
  var xe = Object.prototype.hasOwnProperty;
  var Re = (i, t) => {
    for (var e in t) pt(i, e, { get: t[e], enumerable: true });
  }, Ae = (i, t, e, r) => {
    if (t && typeof t == "object" || typeof t == "function") for (let s of ye(t)) !xe.call(i, s) && s !== e && pt(i, s, { get: () => t[s], enumerable: !(r = be(t, s)) || r.enumerable });
    return i;
  };
  var Ee = (i) => Ae(pt({}, "__esModule", { value: true }), i);
  var Wi = {};
  Re(Wi, { PALETTES: () => Z, WaveController: () => nt });
  var Z = { colorful: { colors: [[255, 201, 21], [126, 196, 255], [180, 40, 230], [235, 100, 160], [255, 176, 122], [154, 160, 255], [127, 217, 238]], ahead: [255, 122, 182], behind: [90, 190, 255] }, green: { colors: [[53, 186, 0], [140, 235, 90], [0, 196, 110], [190, 250, 130], [40, 160, 60], [110, 225, 160], [90, 210, 40]], ahead: [196, 255, 120], behind: [0, 150, 70] }, ocean: { colors: [[40, 120, 255], [90, 200, 255], [20, 80, 200], [120, 230, 240], [60, 150, 255], [150, 180, 255], [0, 180, 220]], ahead: [150, 230, 255], behind: [30, 70, 220] }, sunset: { colors: [[255, 140, 60], [255, 90, 120], [255, 200, 80], [240, 70, 90], [255, 170, 120], [220, 90, 200], [255, 120, 80]], ahead: [255, 220, 120], behind: [200, 60, 160] }, mono: { colors: [[240, 240, 245], [200, 205, 215], [255, 255, 255], [170, 175, 190], [225, 228, 235], [190, 195, 205], [245, 245, 250]], ahead: [255, 255, 255], behind: [160, 165, 180] } }, at = (i, t, e) => [i[0] + (t[0] - i[0]) * e, i[1] + (t[1] - i[1]) * e, i[2] + (t[2] - i[2]) * e];
  function Te(i) {
    return { colors: [i, at(i, [255, 255, 255], 0.25), i, at(i, [0, 0, 0], 0.15)], ahead: at(i, [255, 255, 255], 0.45), behind: at(i, [0, 0, 0], 0.3) };
  }
  function Se(i) {
    let t = parseInt(i.replace("#", ""), 16);
    return [t >> 16 & 255, t >> 8 & 255, t & 255];
  }
  function Ot(i) {
    let t = { type: i, anticipation: 0.5, travel: 2.28, launchGap: 0, linger: -0.35, rimFade: 3.03, returnSpeed: 1.45, pull: 24, inhale: 56, gatherGlow: 0.33, gatherDots: 1, amplitude: 34, lensWidth: 150, aberration: 0.78, swell: 22, blur: 18, blurAhead: 90, blurBehind: 240, lead: 130, tail: 300, strength: 0.92, rimWidth: 14, rimUnevenness: 1, rimStrength: 0.82, rimSoftness: 343, cornerRadius: 62, rimPulse: 0.6, hairlineWidth: 1.5, hairlineOpacity: 0.9, hairlineWhite: 0.95, hairlineLinger: 0.47, hairlineFade: 3, orientation: 0.5, particleCount: 64, particleSize: 1.8, particleReach: 150, particleFlight: 30, particleGap: 24, particleLife: 2.19, particleSpread: 1, palette: Z.colorful };
    return i !== "center" ? t : { ...t, anticipation: 0.25, travel: 3.43, rimFade: 2.51, hairlineLinger: 0.96, strength: 0.6, rimStrength: 0.6, aberration: 0, gatherGlow: 0, gatherDots: 0, particleCount: 89, particleLife: 3.93, particleSpread: 0.64, palette: Z.green, cornerRadius: 48, pull: 14.4, inhale: 33.6, amplitude: 20.4, lensWidth: 90, swell: 13.2, blur: 10.8, blurAhead: 54, blurBehind: 144, lead: 78, tail: 180, rimSoftness: 205.8, particleReach: 90, particleFlight: 18, particleGap: 11 };
  }
  function it(i) {
    return i.anticipation + Math.max(i.travel * 0.6, i.linger + i.rimFade, i.linger + i.hairlineLinger + i.hairlineFade, i.particleLife);
  }
  function mt(i, t, e, r) {
    let s = (n, a, l) => {
      let o = 1 - n;
      return 3 * o * o * n * a + 3 * o * n * n * l + n * n * n;
    };
    return (n) => {
      if (n <= 0) return 0;
      if (n >= 1) return 1;
      let a = 0, l = 1;
      for (let o = 0; o < 24; o++) {
        let h = (a + l) / 2;
        s(h, i, e) < n ? a = h : l = h;
      }
      return s((a + l) / 2, t, r);
    };
  }
  var ne = mt(0.22, 1, 0.36, 1), et = [0.22, 1, 0.36, 1], Nt = ne;
  function ke(i) {
    let t = i.easeX1 ?? 0.22, e = i.easeY1 ?? 1, r = i.easeX2 ?? 0.36, s = i.easeY2 ?? 1;
    return t === 0.22 && e === 1 && r === 0.36 && s === 1 ? ne : ((t !== et[0] || e !== et[1] || r !== et[2] || s !== et[3]) && (et = [t, e, r, s], Nt = mt(Math.min(Math.max(t, 0), 1), e, Math.min(Math.max(r, 0), 1), s)), Nt);
  }
  var qt = mt(0.42, 0, 0.58, 1), z = (i, t, e) => {
    let r = Math.min(Math.max((e - i) / (t - i), 0), 1);
    return r * r * (3 - 2 * r);
  };
  function Et() {
    return { ox: 0, oy: 0, tilt: 0, spine: 0, radius: 0, moved: 0, squash: 1, time: 0, energy: 0, swell: 0, width: 0, height: 0, gravity: 0, glow: 0, clearRadius: 0, hairClearRadius: 0, rim: 0, sparkle: 0, flying: 0, launched: false, hasCleared: false, ring: false, sideways: false, hold: 0 };
  }
  var oe = 60, Me = 1.4, Fe = 0.22, Ce = 0.5, Pe = 100, Le = 0.45, $e = 0.2, ze = 0.55;
  function vt(i, t, e, r, s, n, a) {
    let l = it(s), o = Math.min(Math.max(i, 0), 1) * l, h = o - s.anticipation, u = z(0, Math.max(s.anticipation, 1e-3), o), c = Math.min(Math.max(h / s.travel, 0), 1), d = ke(s)(c), v = s.type === "center", b = s.type === "horizontal", f = v ? 1 : Me, y = t.x + t.w / 2, g = t.y + t.h / 2, R = Math.min(t.w, t.h) / 2, w = b ? t.h : t.w, p = v ? 0 : Math.max(0, w / 2 - R), A = b ? Math.PI / 2 : 0, C = Math.cos(A), $ = Math.sin(A), F = 0;
    if (!v && n) {
      let V = b ? n.y - g : n.x - y;
      F = Math.min(Math.max(V / Math.max(w / 2, 1), -1), 1);
    }
    let k = F * w / 2 * s.orientation, D = F * s.orientation * Le, I = A + D, S = z(0, 0.45, d), _ = Math.cos(I), W = Math.sin(I), U = 0;
    for (let V = 0; V < 4; V++) {
      let zt = (V & 1 ? e : 0) - y - k * C, Dt = (V & 2 ? r : 0) - g - k * $;
      U = Math.max(U, Math.hypot((_ * zt + W * Dt) * f, -W * zt + _ * Dt));
    }
    let m = U + (s.swell + oe) * f, x = 1 - z($e, ze, c), T = R + Math.max(s.launchGap, 0), P = h < 0 ? T + s.inhale * (1 - u) : T + (m + Pe - T) * d, M = Math.min(Ce * Math.max(s.gatherGlow, 0), 1), L = R - s.rimSoftness, B = U + (s.rimSoftness + s.swell) * f, E = a ?? Et(), j = z(0, 0.1, d);
    return E.ox = y + k * j * C, E.oy = g + k * j * $, E.tilt = A + D * j, E.spine = p * (1 - S), E.radius = P, E.moved = d, E.squash = 1 + (f - 1) * z(0, 0.5, d), E.time = o, E.energy = z(0, 0.05, c) * x, E.swell = s.swell * z(0, 0.3, d), E.width = e, E.height = r, E.gravity = s.pull * u * (1 - z(0, Fe, h)), E.glow = h < 0 ? M * u : (M + (1 - M) * z(0, 0.07, c)) * x, E.clearRadius = L + (B - L) * qt((h - s.linger) / Math.max(s.rimFade, 0.01)), E.hairClearRadius = L + (B - L) * qt((h - s.linger - s.hairlineLinger) / Math.max(s.hairlineFade, 0.01)), E.rim = s.rimStrength * z(0, 0.1, c) * (1 - z(0.9, 1, o / l)), E.sparkle = z(0, Math.max(s.anticipation, 1e-3) * 0.35, o), E.flying = Math.max(h, 0), E.launched = h > 0, E.hasCleared = P > m, E.ring = v, E.sideways = b, E.hold = v ? R : 0, E;
  }
  var K = 7, De = new Float32Array(K * 3), wt = (i, t, e) => {
    let r = Math.sin(i * t + e) * 43758.5453;
    return r - Math.floor(r);
  };
  function Gt(i, t, e, r, s) {
    let n = Math.max(t / 2 - r, 0), a = Math.max(e / 2 - r, 0), l = 4 * (n + a + 0.5 * Math.PI * r), o = De;
    for (let h = 0; h < K; h++) {
      let u = wt(h, 12.9898, 1.3), c = wt(h, 78.233, 4.1), d = wt(h, 39.425, 2.7), v = l * (h + 0.35 * u) / K + i * (-22 + 44 * c) * (1 + 2 * s), b = l / K * (0.2 + 0.25 * d), f = (0.25 + 0.3 * s) * Math.sin(i * (1.1 + 1.2 * u) * (1 + s) + h * 2.4);
      o[h * 3] = v, o[h * 3 + 1] = b, o[h * 3 + 2] = (0.2 + 2.6 * c) * (1 + f);
    }
    return o;
  }
  var _e = 0.22, Be = 0.3, lt = (i, t, e) => {
    let r = Math.sin(i * 12.9898 + t * 78.233 + e * 37.719) * 43758.5453;
    return r - Math.floor(r);
  };
  function Ue(i) {
    let t = [];
    for (let e = 0; e < Math.round(i.particleCount); e++) {
      let r = e + 1, s = (a) => r * a % 1, n = s(0.5497004779);
      t.push({ index: r, column: (s(0.7548776662) * 2 - 1) * 0.92, heading: s(0.7548776662) * 2 * Math.PI, pace: 0.35 + 0.72 * Math.sqrt(s(0.8191725134)), drift: 15 + 50 * s(0.6710436067), sway: 3 + 11 * s(0.4142135624), swayRate: 2.5 + 3.5 * s(0.7320508076), twinkleRate: 8 + 12 * s(0.2360679775), phase: s(0.6180339887) * 2 * Math.PI, life: i.particleLife * (0.4 + 0.6 * s(0.6457513111)), size: i.particleSize * (0.55 + 0.45 * n * n), brightness: 0.3 + 0.7 * s(0.6055512755), hop: 0.16 + 0.14 * s(0.1231056256), hopOffset: s(0.472135955) });
    }
    return t;
  }
  function Ie(i, t, e, r, s = { x: 0, y: 0, a: 0 }) {
    let n = 0.5 + 0.5 * Math.sin(t.time * i.twinkleRate + i.phase), a = i.brightness * (0.7 + 0.3 * n), l = Math.min(Math.max(r.particleSpread, 0), 1), o = e.x + e.w / 2, h = e.y + e.h / 2;
    if (!t.launched) {
      let R = t.time / i.hop + i.hopOffset, w = Math.floor(R), p = R - w, A = z(0, 0.25, p) * (1 - z(0.55, 1, p)), C = 1 - z(r.anticipation * 0.75, r.anticipation, t.time), $ = t.sparkle * A * C * a * r.gatherDots;
      if (t.ring) {
        let B = lt(i.index, w, 1) * 2 * Math.PI, E = Math.min(e.w, e.h) / 2 + r.particleGap + r.particleFlight, j = E + Math.max(r.particleReach - E, 0) * lt(i.index, w, 2) - r.particleFlight * p * p;
        return s.x = o + Math.cos(B) * j, s.y = h + Math.sin(B) * j, s.a = $, s;
      }
      let F = (t.sideways ? e.h : e.w) / 2, k = (t.sideways ? e.w : e.h) / 2, D = (lt(i.index, w, 1) * 2 - 1) * (F + 24), I = r.particleGap + r.particleFlight, S = I + Math.max(r.particleReach - I, 0) * lt(i.index, w, 2), _ = Math.min(e.w, e.h) / 2, W = k + S, U = Math.min(Math.max(D, -F + _), F - _), m = t.sideways ? o + W : o + D, x = t.sideways ? h + D : h - W, T = (t.sideways ? o + k : o + U) - m, P = (t.sideways ? h + U : h - k) - x, M = Math.max(Math.hypot(T, P), 1), L = r.particleFlight * p * p;
      return s.x = m + T / M * L, s.y = x + P / M * L, s.a = $, s;
    }
    let u = (1 - z(i.life * 0.55, i.life, t.flying)) * a, c = i.sway * Math.sin(i.swayRate * t.flying + i.phase) * Math.min(t.flying / 0.25, 1);
    if (t.ring) {
      let R = Math.min(e.w, e.h) / 2, w = R + ((t.radius - R) * i.pace + i.drift * t.flying) * l, p = Math.cos(i.heading), A = Math.sin(i.heading);
      return s.x = t.ox + p * w - A * c, s.y = t.oy + A * w + p * c, s.a = u, s;
    }
    let d = Math.min(e.w, e.h) / 2, v = 1 + _e * t.moved * i.pace * l, b = i.column * (t.sideways ? e.h : e.w) / 2 * v + c, f = (d + (t.radius - d) * i.pace * l) * (1 - Be * i.column * i.column) + i.drift * t.flying * l, y = Math.cos(t.tilt), g = Math.sin(t.tilt);
    return s.x = t.ox + y * b + g * f, s.y = t.oy + g * b - y * f, s.a = u, s;
  }
  function bt(i) {
    let t = (o) => {
      let h = o / 255;
      return h <= 0.04045 ? h / 12.92 : Math.pow((h + 0.055) / 1.055, 2.4);
    }, [e, r, s] = [t(i[0]), t(i[1]), t(i[2])], n = Math.cbrt(0.4122214708 * e + 0.5363325363 * r + 0.0514459929 * s), a = Math.cbrt(0.2119034982 * e + 0.6806995451 * r + 0.1073969566 * s), l = Math.cbrt(0.0883024619 * e + 0.2817188376 * r + 0.6299787005 * s);
    return [0.2104542553 * n + 0.793617785 * a - 0.0040720468 * l, 1.9779984951 * n - 2.428592205 * a + 0.4505937099 * l, 0.0259040371 * n + 0.7827717662 * a - 0.808675766 * l];
  }
  var yt = `#version 300 es
in vec2 aPos;
out vec2 vUv;
void main() {
  vUv = aPos * 0.5 + 0.5;
  gl_Position = vec4(aPos, 0.0, 1.0);
}`, We = `#version 300 es
precision highp float;
in vec2 vUv;
uniform sampler2D uTex;
uniform vec2 uStep;
uniform float uSigma;
out vec4 outColor;
void main() {
  float r = ceil(uSigma * 3.0);
  vec4 acc = vec4(0.0);
  float wsum = 0.0;
  for (float i = -48.0; i <= 48.0; i += 1.0) {
    if (abs(i) > r) continue;
    float w = exp(-0.5 * i * i / (uSigma * uSigma));
    acc += texture(uTex, vUv + uStep * i) * w;
    wsum += w;
  }
  outColor = acc / wsum;
}`, Oe = `#version 300 es
precision highp float;
in vec2 vUv;
uniform sampler2D uTex;
uniform float uLod;
out vec4 outColor;
void main() { outColor = textureLod(uTex, vUv, uLod); }`, Ne = `#version 300 es
precision highp float;
uniform vec2 uSize;
uniform vec2 uPx;
uniform float uF[19];
uniform sampler2D uC0;
uniform sampler2D uC1;
uniform sampler2D uC2;
uniform sampler2D uR0;
uniform sampler2D uR1;
uniform sampler2D uR2;
uniform int uContent;
uniform int uRevealed;
uniform int uLens;
uniform int uLive;
uniform int uSame;
uniform int uRound;
uniform float uFloor;
uniform float uAmplitude;
uniform float uLensWidth;
uniform float uAberration;
uniform float uBlur;
uniform float uBlurAhead;
uniform float uBlurBehind;
uniform float uNear;
uniform vec3 uPal[9];
uniform int uPalCount;
uniform vec3 uAhead;
uniform vec3 uBehind;
uniform float uLead;
uniform float uTail;
uniform float uStrength;
uniform float uRimWidth;
uniform float uRimSoftness;
uniform float uCorner;
uniform float uUneven;
uniform float uPulse;
uniform float uHairW;
uniform float uHairO;
uniform float uHairWhite;
uniform vec3 uLumps[${K}];
out vec4 outColor;

const float coverZone = ${oe.toFixed(1)};
const float PI = 3.14159265;

struct Field { float d; vec2 n; vec2 q; vec2 raw; float g; };

float heldAt(vec2 p) {
  if (uF[16] <= 0.0) return 1.0;
  return smoothstep(uF[16] * 0.9, uF[16] * 1.8, length(p - vec2(uF[0], uF[1])));
}

Field fieldAt(vec2 p) {
  vec2 raw = p - vec2(uF[0], uF[1]);
  float cs = cos(uF[14]), sn = sin(uF[14]);
  vec2 q = vec2(cs * raw.x + sn * raw.y, -sn * raw.x + cs * raw.y);
  float spine = uF[2], radius = uF[3], squash = uF[4], time = uF[5], swell = uF[7];
  float mx = q.x * squash;
  vec2 v = vec2(max(abs(mx) - spine, 0.0), q.y);
  float l = max(length(v), 1e-3);
  vec2 grad = vec2(v.x * sign(q.x) * squash, v.y) / l;
  float g = max(length(grad), 1e-3);
  float bend;
  if (uF[15] > 0.5) {
    float a = atan(q.y, q.x);
    bend = 0.62 * sin(2.0 * a + time * 1.1) + 0.38 * sin(3.0 * a - time * 1.5 + 1.7);
  } else {
    float s = mx * 0.0058;
    bend = 0.62 * sin(s + time * 1.1) + 0.38 * sin(s * 2.1 - time * 1.5 + 1.7);
  }
  vec2 n = grad / g;
  Field o;
  o.d = (l - radius) / g + swell * bend;
  o.n = vec2(cs * n.x - sn * n.y, sn * n.x + cs * n.y);
  o.q = q;
  o.raw = raw;
  o.g = g;
  return o;
}

/* The progressive blur, as the stacked blurred copies: near over sharp, far
   over that, each taking over where the last ends.

   Every read names its level. These calls sit inside branches that differ
   from one pixel to the next, where the derivatives a plain texture() picks
   its mip level from are undefined: along each branch's boundary it would
   read a far smaller level, and draw the boundary as a thin dotted line. */
vec3 side(sampler2D a, sampler2D b, sampler2D c, vec2 s, float tn, float tf) {
  vec2 uv = clamp(s, vec2(0.5), uSize - 0.5) / uSize;
  vec3 col = textureLod(a, uv, 0.0).rgb;
  if (tn > 0.0) col = mix(col, textureLod(b, uv, 0.0).rgb, tn);
  if (tf > 0.0) col = mix(col, textureLod(c, uv, 0.0).rgb, tf);
  return col;
}

const vec3 spectrum[5] = vec3[5](
  vec3(0.571, 0.0, 0.0), vec3(0.343, 0.206, 0.0), vec3(0.086, 0.588, 0.086), vec3(0.0, 0.206, 0.343), vec3(0.0, 0.0, 0.571)
);

vec3 lensed(int which, vec2 s, vec2 split, float tn, float tf) {
  if (dot(split, split) < 0.0625) {
    return which == 0 ? side(uC0, uC1, uC2, s, tn, tf) : side(uR0, uR1, uR2, s, tn, tf);
  }
  vec3 o = vec3(0.0);
  for (int i = 0; i < 5; i++) {
    float along = float(i) / 4.0 * 2.0 - 1.0;
    vec3 c = which == 0 ? side(uC0, uC1, uC2, s + split * along, tn, tf) : side(uR0, uR1, uR2, s + split * along, tn, tf);
    o += c * spectrum[i];
  }
  return o;
}

float continuousRectSDF(vec2 p, vec2 halfSize, float radius) {
  float a = min(radius * 1.528665, min(halfSize.x, halfSize.y));
  vec2 q = abs(p) - (halfSize - a);
  if (q.x <= 0.0 || q.y <= 0.0) return max(abs(p.x) - halfSize.x, abs(p.y) - halfSize.y);
  const float n = 3.26;
  vec2 u = q / a;
  float norm = pow(pow(u.x, n) + pow(u.y, n), 1.0 / n);
  vec2 gg = pow(u / max(norm, 1e-4), vec2(n - 1.0));
  return (norm - 1.0) * a / max(length(gg), 1e-3);
}

/* The area's edge: the continuous corners of an iOS screen, or the circular
   ones CSS draws. */
float edgeSDF(vec2 p, vec2 halfSize, float radius) {
  if (uRound == 0) return continuousRectSDF(p, halfSize, radius);
  float r = min(radius, min(halfSize.x, halfSize.y));
  vec2 q = abs(p) - (halfSize - r);
  return length(max(q, 0.0)) + min(max(q.x, q.y), 0.0) - r;
}

vec2 perimeterAt(vec2 p, vec2 halfSize, float r) {
  float ex = max(halfSize.x - r, 0.0);
  float ey = max(halfSize.y - r, 0.0);
  float arc = 0.5 * PI * r;
  float P = 4.0 * (ex + ey + arc);
  float ax = abs(p.x), ay = abs(p.y);
  if (ax > ex && ay > ey) {
    vec2 v = p - vec2(sign(p.x) * ex, sign(p.y) * ey);
    float a, base;
    if (p.x >= 0.0 && p.y < 0.0) { a = atan(v.x, -v.y); base = ex; }
    else if (p.x >= 0.0) { a = atan(v.y, v.x); base = ex + arc + 2.0 * ey; }
    else if (p.y >= 0.0) { a = atan(-v.x, v.y); base = 3.0 * ex + 2.0 * arc + 2.0 * ey; }
    else { a = atan(-v.y, -v.x); base = 3.0 * ex + 3.0 * arc + 4.0 * ey; }
    return vec2(base + r * clamp(a, 0.0, 0.5 * PI), P);
  }
  bool sideHit = ax > ex ? true : (ay > ey ? false : (halfSize.x - ax) < (halfSize.y - ay));
  if (sideHit) return vec2(p.x >= 0.0 ? ex + arc + (p.y + ey) : 3.0 * ex + 3.0 * arc + 2.0 * ey + (ey - p.y), P);
  return vec2(p.y < 0.0 ? (p.x >= 0.0 ? p.x : P + p.x) : ex + 2.0 * arc + 2.0 * ey + (ex - p.x), P);
}

float rimThickness(float s, float P) {
  float t = 0.08;
  for (int i = 0; i < ${K}; i++) {
    float ds = s - uLumps[i].x;
    ds -= P * floor(ds / P + 0.5);
    float k = ds / uLumps[i].y;
    t += uLumps[i].z * exp(-k * k);
  }
  return t / 1.0498;
}

float dither(vec2 p) { return fract(52.9829189 * fract(dot(p, vec2(0.06711056, 0.00583715)))) - 0.5; }

vec3 paletteAt(float u) {
  float x = fract(u) * float(uPalCount);
  int i = min(int(x), uPalCount - 1);
  int j = i + 1 == uPalCount ? 0 : i + 1;
  float m = fract(x);
  m = m * m * (3.0 - 2.0 * m);
  return mix(uPal[i], uPal[j], m);
}

vec3 oklabToSRGB(vec3 c) {
  float l = c.x + 0.3963377774 * c.y + 0.2158037573 * c.z;
  float m = c.x - 0.1055613458 * c.y - 0.0638541728 * c.z;
  float s = c.x - 0.0894841775 * c.y - 1.2914855480 * c.z;
  l = l * l * l; m = m * m * m; s = s * s * s;
  vec3 lin = clamp(vec3(
    4.0767416621 * l - 3.3077115913 * m + 0.2309699292 * s,
    -1.2684380046 * l + 2.6097574011 * m - 0.3413193965 * s,
    -0.0041960863 * l - 0.7034186147 * m + 1.7076147010 * s
  ), 0.0, 1.0);
  return mix(12.92 * lin, 1.055 * pow(lin, vec3(1.0 / 2.4)) - 0.055, step(vec3(0.0031308), lin));
}

void main() {
  vec2 p = vec2(gl_FragCoord.x, uPx.y - gl_FragCoord.y) * (uSize.x / uPx.x);

  if (uLive == 0) {
    outColor = vec4(uRevealed == 1 ? textureLod(uR0, p / uSize, 0.0).rgb : textureLod(uC0, p / uSize, 0.0).rgb, 1.0);
    return;
  }

  Field w = fieldAt(p);
  float energy = uF[6], gravity = uF[10];
  float held = heldAt(p);

  // \u2500\u2500\u2500 The two screens, through the swell (waveLens) \u2500\u2500\u2500
  vec2 s = p;
  vec2 split = vec2(0.0);
  if (uLens == 1) {
    float u = w.d / (uLensWidth * (w.d > 0.0 ? 0.85 : 1.5));
    float lift = exp(-u * u);
    float r = max(length(w.raw), 1.0);
    vec2 swollen = w.n * energy * uAmplitude * lift * held;
    vec2 inward = w.raw / r;
    s = p - swollen + inward * gravity * exp(-r / 900.0) * held;
    split = (swollen - inward * gravity * exp(-r / 240.0) * held) * uAberration;
  }
  // The progressive blur, read where the pixel is (waveBlurMask).
  float bu = w.d / (w.d > 0.0 ? uBlurAhead : uBlurBehind);
  float radius = energy * uBlur * exp(-bu * bu) * held;
  float tn = clamp(radius / max(uNear, 1e-3), 0.0, 1.0);
  tn = tn * tn * (3.0 - 2.0 * tn);
  float tf = clamp((radius - uNear) / max(uBlur - uNear, 1e-3), 0.0, 1.0);
  tf = tf * tf * (3.0 - 2.0 * tf);

  float cover = 1.0;
  if (uContent == 1 && uF[17] > 0.5) cover = smoothstep(-coverZone, coverZone, w.d);
  if (uContent == 0) cover = 0.0;

  // How much of this pixel the canvas owns. All of it when opaque; over a
  // page, only what the wave changes: where the lens moves, splits or blurs
  // the screen, and where the revealed screen has taken over from the
  // content the page is still showing. Each reaches 1 well before its
  // effect can be seen, so the hand-over to the page has no seam.
  float own = uFloor;
  if (own < 1.0) {
    float moved = max(smoothstep(0.03, 0.4, length(s - p)), smoothstep(0.03, 0.4, length(split)));
    own = max(own, max(moved, smoothstep(0.0, 0.6, radius)));
    if (uSame == 0 && uContent == 1) own = max(own, 1.0 - smoothstep(0.9, 1.0, cover));
  }

  vec3 col = vec3(0.0);
  if (own > 0.0) {
    if (uSame == 1) {
      col = lensed(0, s, split, tn, tf);
    } else {
      bool showRevealed = uRevealed == 1 && w.d <= coverZone + 6.0 && cover < 1.0;
      if (showRevealed) col = lensed(1, s, split, tn, tf);
      if (cover > 0.0) col = mix(col, lensed(0, s, split, tn, tf), cover);
    }
  }

  // \u2500\u2500\u2500 The colour (waveBand) \u2500\u2500\u2500
  float d = w.d, time = uF[5], glow = uF[11], rim = uF[13];
  vec2 c = p - uSize * 0.5;
  float inset = max(-edgeSDF(c, uSize * 0.5, uCorner), 0.0);
  bool nearEdge = rim > 0.0 && inset < max(uRimWidth * 2.2 * (1.0 + 1.9 * uUneven), uHairW * 0.5 + 0.75);
  if (glow <= 0.0 && !nearEdge) {
    outColor = vec4((col + dither(gl_FragCoord.xy) / 255.0) * own, own);
    return;
  }
  bool ring = uF[15] > 0.5;
  float turn = atan(w.q.y, w.q.x);
  float along = w.q.x * 0.0068;
  float lobes = ring
    ? 0.5 + 0.5 * sin(2.0 * turn + time * 1.4) * cos(turn - time * 0.7 + 1.2)
    : 0.5 + 0.5 * sin(along * 1.3 + time * 1.4) * cos(along * 0.6 - time * 0.7 + 1.2);
  float bandA = 0.0;
  if (glow > 0.0 && d < uLead) {
    if (d >= 0.0) {
      float k = 1.0 - d / uLead;
      bandA = k * k * k * (k * (k * 6.0 - 15.0) + 10.0);
    } else {
      bandA = pow(1.0 - clamp(-d / (uTail * mix(0.6, 1.3, lobes)), 0.0, 1.0), 2.3);
    }
    bandA *= glow * uStrength * mix(0.6, 1.0, exp(-inset / 140.0)) * held;
  }
  float aroundA = atan(c.y / uSize.y, c.x / uSize.x);
  float rimA = 0.0;
  float hairA = 0.0;
  float shimmer = 0.5;
  if (nearEdge) {
    vec2 edge = perimeterAt(c, uSize * 0.5, uCorner);
    float thickness = 1.0;
    if (uUneven > 0.0) thickness = max(1.0 + (rimThickness(edge.x, edge.y) - 1.0) * uUneven, 0.04);
    float hk = inset / (uRimWidth * thickness);
    float hug = exp(-hk * hk);
    float reached = 1.0 - smoothstep(-uLead * 0.7, uLead * 0.5, d);
    float kept = smoothstep(-uRimSoftness, uRimSoftness, d + (uF[3] - uF[12]) / w.g);
    shimmer = 0.5 + 0.5 * sin(time * 3.4 - edge.x / edge.y * 4.0 * PI);
    rimA = hug * reached * kept * rim * mix(1.0, 0.7 + 0.3 * shimmer, uPulse);
    if (uHairW > 0.0) {
      float line = 1.0 - smoothstep(uHairW * 0.5, uHairW * 0.5 + 0.75, inset);
      float hairKept = smoothstep(-uRimSoftness, uRimSoftness, d + (uF[3] - uF[18]) / w.g);
      hairA = line * reached * hairKept * rim * uHairO
        * mix(0.5, 1.0, smoothstep(0.1, 1.5, thickness))
        * mix(1.0, 0.55 + 0.45 * shimmer, uPulse);
    }
  }
  float a = 1.0 - (1.0 - bandA) * (1.0 - rimA);
  float total = 1.0 - (1.0 - a) * (1.0 - hairA);
  if (total <= 0.0005) {
    outColor = vec4((col + dither(gl_FragCoord.xy) / 255.0) * own, own);
    return;
  }
  float flow = 0.62 + (ring ? turn / (2.0 * PI) : along * 0.2) + time * 0.13 + d * 0.0015 + (ring ? 0.0 : 0.05 * sin(w.q.y * 0.009 + time));
  vec3 lab = paletteAt(flow);
  lab = mix(lab, uAhead, 0.5 * exp(-pow((d - 30.0) / 50.0, 2.0)));
  lab = mix(lab, uBehind, 0.5 * exp(-pow((d + 84.0) / 72.0, 2.0)));
  lab.yz *= 1.22;
  lab = mix(lab, vec3(0.99, 0.0, 0.0), 0.7 * exp(-pow((d + 8.0) / 26.0, 2.0)));
  vec3 rimLab = paletteAt(aroundA / (2.0 * PI) + time * (0.12 + 0.25 * uPulse) + inset * 0.0012);
  rimLab.yz *= 1.1;
  lab = mix(lab, rimLab, rimA / (rimA + bandA + 1e-4));
  vec3 rgb = oklabToSRGB(lab);
  if (hairA > 0.0) {
    vec3 hair = mix(oklabToSRGB(rimLab), vec3(1.0), uHairWhite * (0.5 + 0.5 * shimmer));
    rgb = (rgb * a * (1.0 - hairA) + hair * hairA) / total;
  }
  float noise = dither(gl_FragCoord.xy) * 2.0 / 255.0;
  // The colour over the screens, as the band view over the transition \u2014
  // premultiplied, so it lies as well over the page where the canvas is clear.
  float over = clamp(total + noise, 0.0, 1.0);
  outColor = vec4(col * own * (1.0 - over) + clamp(rgb + noise, 0.0, 1.0) * over, 1.0 - (1.0 - own) * (1.0 - over));
}`, qe = `#version 300 es
in vec3 aDot;
uniform vec2 uSize;
uniform float uPoint;
out float vA;
void main() {
  vec2 clip = vec2(aDot.x / uSize.x * 2.0 - 1.0, 1.0 - aDot.y / uSize.y * 2.0);
  gl_Position = vec4(clip, 0.0, 1.0);
  gl_PointSize = uPoint;
  vA = aDot.z;
}`, Ge = `#version 300 es
precision highp float;
in float vA;
uniform float uScale;
uniform float uPoint;
out vec4 outColor;
void main() {
  float a = fract(vA);
  float size = floor(vA) / 10.0;
  float r = length(gl_PointCoord - 0.5) * uPoint;
  float edge = size * uScale * 0.5;
  float cov = clamp(edge - r + 0.5, 0.0, 1.0);
  outColor = vec4(vec3(1.0) * a * cov, a * cov);
}`;
  function Xt(i, t, e) {
    let r = i.createShader(t);
    if (i.shaderSource(r, e), i.compileShader(r), !i.getShaderParameter(r, i.COMPILE_STATUS)) throw new Error(`${t === i.VERTEX_SHADER ? "vertex" : "fragment"} shader: ${i.isContextLost() ? "context lost" : i.getShaderInfoLog(r)}`);
    return r;
  }
  function ht(i, t, e) {
    let r = i.createProgram();
    if (i.attachShader(r, Xt(i, i.VERTEX_SHADER, t)), i.attachShader(r, Xt(i, i.FRAGMENT_SHADER, e)), i.bindAttribLocation(r, 0, "aPos"), i.bindAttribLocation(r, 0, "aDot"), i.linkProgram(r), !i.getProgramParameter(r, i.LINK_STATUS)) throw new Error(i.getProgramInfoLog(r) || "link");
    let s = /* @__PURE__ */ new Map();
    return { p: r, loc: (n) => (s.has(n) || s.set(n, i.getUniformLocation(r, n)), s.get(n)) };
  }
  var Xe = ["uC0", "uC1", "uC2", "uR0", "uR1", "uR2"], G = 7;
  function Ht(i) {
    let t = i;
    return { w: t.naturalWidth || t.videoWidth || t.displayWidth || t.width || 1, h: t.naturalHeight || t.videoHeight || t.displayHeight || t.height || 1 };
  }
  var dt = class {
    constructor(t, e = {}) {
      this.canvas = t, this.screens = { content: null, revealed: null }, this.blank = null, this.sizePt = { w: 1, h: 1 }, this.farBlur = -1, this.field = new Float32Array(19), this.dotsSize = 0, this.pal = new Float32Array(27), this.palKey = null, this.ahead = new Float32Array(3), this.behind = new Float32Array(3), this.scratches = /* @__PURE__ */ new Map(), this.alpha = !!e.alpha;
      let r = t.getContext("webgl2", { antialias: false, premultipliedAlpha: true, alpha: this.alpha, depth: false, stencil: false, preserveDrawingBuffer: false });
      if (this.ok = !!r, this.gl = r, !r) {
        this.quad = this.dots = null, this.main = this.blur = this.copy = this.dot = null;
        return;
      }
      this.main = ht(r, yt, Ne), this.blur = ht(r, yt, We), this.copy = ht(r, yt, Oe), this.dot = ht(r, qe, Ge), this.quad = r.createBuffer(), r.bindBuffer(r.ARRAY_BUFFER, this.quad), r.bufferData(r.ARRAY_BUFFER, new Float32Array([-1, -1, 1, -1, -1, 1, 1, 1]), r.STATIC_DRAW), this.dots = r.createBuffer();
    }
    get lost() {
      return !this.ok || this.gl.isContextLost();
    }
    get maxTextureSize() {
      return this.ok ? this.gl.getParameter(this.gl.MAX_TEXTURE_SIZE) : 0;
    }
    has(t) {
      return !!this.screens[t];
    }
    texture(t, e, r, s = false) {
      let n = this.gl, a = n.createTexture();
      return n.bindTexture(n.TEXTURE_2D, a), n.pixelStorei(n.UNPACK_PREMULTIPLY_ALPHA_WEBGL, false), r ? n.texImage2D(n.TEXTURE_2D, 0, n.RGBA, n.RGBA, n.UNSIGNED_BYTE, r) : n.texImage2D(n.TEXTURE_2D, 0, n.RGBA, t, e, 0, n.RGBA, n.UNSIGNED_BYTE, null), n.texParameteri(n.TEXTURE_2D, n.TEXTURE_MIN_FILTER, s ? n.LINEAR_MIPMAP_LINEAR : n.LINEAR), n.texParameteri(n.TEXTURE_2D, n.TEXTURE_MAG_FILTER, n.LINEAR), n.texParameteri(n.TEXTURE_2D, n.TEXTURE_WRAP_S, n.CLAMP_TO_EDGE), n.texParameteri(n.TEXTURE_2D, n.TEXTURE_WRAP_T, n.CLAMP_TO_EDGE), s && n.generateMipmap(n.TEXTURE_2D), a;
    }
    target(t, e) {
      let r = this.gl, s = this.texture(t, e), n = r.createFramebuffer();
      return r.bindFramebuffer(r.FRAMEBUFFER, n), r.framebufferTexture2D(r.FRAMEBUFFER, r.COLOR_ATTACHMENT0, r.TEXTURE_2D, s, 0), { tex: s, fb: n, w: t, h: e };
    }
    drop(t) {
      t && (this.gl.deleteTexture(t.tex), this.gl.deleteFramebuffer(t.fb));
    }
    quadDraw(t) {
      let e = this.gl;
      e.useProgram(t.p), e.bindBuffer(e.ARRAY_BUFFER, this.quad), e.enableVertexAttribArray(0), e.vertexAttribPointer(0, 2, e.FLOAT, false, 0, 0), e.drawArrays(e.TRIANGLE_STRIP, 0, 4);
    }
    blurred(t, e, r, s, n) {
      let a = this.gl, l = e / this.sizePt.w, o = s * l, h = Math.max(1, Math.round(o / 5)), u = Math.max(1, Math.round(e / h)), c = Math.max(1, Math.round(r / h)), d = n;
      (!d || d.w !== u || d.h !== c) && (this.drop(d), d = this.target(u, c));
      let v = this.scratch(u, c);
      a.viewport(0, 0, u, c), a.bindFramebuffer(a.FRAMEBUFFER, d.fb), a.activeTexture(a.TEXTURE0), a.bindTexture(a.TEXTURE_2D, t), a.useProgram(this.copy.p), a.uniform1i(this.copy.loc("uTex"), 0), a.uniform1f(this.copy.loc("uLod"), Math.log2(h)), this.quadDraw(this.copy);
      let b = o / h;
      return a.useProgram(this.blur.p), a.uniform1i(this.blur.loc("uTex"), 0), a.uniform1f(this.blur.loc("uSigma"), Math.max(b, 0.01)), a.bindFramebuffer(a.FRAMEBUFFER, v.fb), a.bindTexture(a.TEXTURE_2D, d.tex), a.uniform2f(this.blur.loc("uStep"), 1 / u, 0), this.quadDraw(this.blur), a.bindFramebuffer(a.FRAMEBUFFER, d.fb), a.bindTexture(a.TEXTURE_2D, v.tex), a.uniform2f(this.blur.loc("uStep"), 0, 1 / c), this.quadDraw(this.blur), a.bindFramebuffer(a.FRAMEBUFFER, null), d;
    }
    scratch(t, e) {
      let r = `${t}x${e}`, s = this.scratches.get(r);
      return s || (s = this.target(t, e), this.scratches.set(r, s)), s;
    }
    setScreen(t, e, r, s, n = "content") {
      if (!this.ok) return;
      let a = this.gl, { w: l, h: o } = Ht(t);
      this.sizePt.w = e, this.sizePt.h = r;
      let h = this.screens[n];
      h && (h.w !== l || h.h !== o) && (this.dropScreen(h), h = null), h ? (a.bindTexture(a.TEXTURE_2D, h.sharp), a.pixelStorei(a.UNPACK_PREMULTIPLY_ALPHA_WEBGL, false), a.texImage2D(a.TEXTURE_2D, 0, a.RGBA, a.RGBA, a.UNSIGNED_BYTE, t), a.generateMipmap(a.TEXTURE_2D)) : h = { sharp: this.texture(l, o, t, true), near: null, far: null, w: l, h: o }, h.near = this.blurred(h.sharp, h.w, h.h, G, h.near), h.far = this.blurred(h.sharp, h.w, h.h, Math.max(s, G), h.far), this.screens[n] = h, this.farBlur = s;
    }
    setSize(t, e) {
      this.sizePt.w = Math.max(t, 1), this.sizePt.h = Math.max(e, 1);
    }
    clearScreen(t) {
      this.ok && (this.dropScreen(this.screens[t]), this.screens[t] = null);
    }
    dropScreen(t) {
      t && (this.gl.deleteTexture(t.sharp), this.drop(t.near), this.drop(t.far));
    }
    patchScreen(t, e, r, s) {
      if (!this.ok) return;
      let n = this.screens[t];
      if (!n) return;
      let { w: a, h: l } = Ht(e);
      if (r < 0 || s < 0 || r + a > n.w || s + l > n.h) return;
      let o = this.gl;
      o.bindTexture(o.TEXTURE_2D, n.sharp), o.pixelStorei(o.UNPACK_PREMULTIPLY_ALPHA_WEBGL, false), o.texSubImage2D(o.TEXTURE_2D, 0, r, s, o.RGBA, o.UNSIGNED_BYTE, e), o.generateMipmap(o.TEXTURE_2D);
    }
    reblur(t) {
      if (!this.ok) return;
      let e = this.screens[t];
      e && (e.near = this.blurred(e.sharp, e.w, e.h, G, e.near), e.far = this.blurred(e.sharp, e.w, e.h, Math.max(this.farBlur, G), e.far));
    }
    setBlur(t) {
      if (!(!this.ok || t === this.farBlur)) {
        this.farBlur = t;
        for (let e of [this.screens.content, this.screens.revealed]) e && (e.far = this.blurred(e.sharp, e.w, e.h, Math.max(t, G), e.far));
      }
    }
    clear() {
      if (!this.ok) return;
      let t = this.gl;
      t.bindFramebuffer(t.FRAMEBUFFER, null), t.viewport(0, 0, this.canvas.width, this.canvas.height), t.clearColor(0, 0, 0, 0), t.clear(t.COLOR_BUFFER_BIT);
    }
    blankTexture() {
      if (!this.blank) {
        let t = this.gl;
        this.blank = t.createTexture(), t.bindTexture(t.TEXTURE_2D, this.blank), t.texImage2D(t.TEXTURE_2D, 0, t.RGBA, 1, 1, 0, t.RGBA, t.UNSIGNED_BYTE, new Uint8Array(4)), t.texParameteri(t.TEXTURE_2D, t.TEXTURE_MIN_FILTER, t.NEAREST), t.texParameteri(t.TEXTURE_2D, t.TEXTURE_MAG_FILTER, t.NEAREST);
      }
      return this.blank;
    }
    render(t, e, r, s, n = {}) {
      if (!this.ok) return;
      let a = this.screens.content;
      if (!a && !this.alpha) return;
      if (!t && this.alpha) {
        this.clear();
        return;
      }
      let l = n.same ? a : this.screens.revealed ?? a, o = this.gl, h = this.canvas.width, u = this.canvas.height;
      o.bindFramebuffer(o.FRAMEBUFFER, null), o.viewport(0, 0, h, u), o.disable(o.BLEND);
      let c = this.main;
      o.useProgram(c.p);
      let d = a ? null : this.blankTexture();
      for (let p = 0; p < 6; p++) {
        let A = p < 3 ? a : l, C = A ? p % 3 === 0 ? A.sharp : p % 3 === 1 ? A.near.tex : A.far.tex : d;
        o.activeTexture(o.TEXTURE0 + p), o.bindTexture(o.TEXTURE_2D, C), o.uniform1i(c.loc(Xe[p]), p);
      }
      o.uniform2f(c.loc("uSize"), this.sizePt.w, this.sizePt.h), o.uniform2f(c.loc("uPx"), h, u);
      let v = !!t;
      if (o.uniform1i(c.loc("uLive"), v ? 1 : 0), !t) {
        o.uniform1i(c.loc("uRevealed"), 0), this.quadDraw(c);
        return;
      }
      let b = a ? Math.min(Math.max(n.gain ?? 1, 0), 1) : 0, f = t.energy * b, y = t.gravity * b, g = this.field;
      g[0] = t.ox, g[1] = t.oy, g[2] = t.spine, g[3] = t.radius, g[4] = t.squash, g[5] = t.time, g[6] = f, g[7] = t.swell, g[8] = t.width, g[9] = t.height, g[10] = y, g[11] = t.glow, g[12] = t.clearRadius, g[13] = t.rim, g[14] = t.tilt, g[15] = t.ring ? 1 : 0, g[16] = t.hold, g[17] = t.launched ? 1 : 0, g[18] = t.hairClearRadius, o.uniform1fv(c.loc("uF"), g);
      let R = f > 0;
      o.uniform1i(c.loc("uContent"), t.hasCleared ? 0 : 1), o.uniform1i(c.loc("uRevealed"), t.launched ? 1 : 0), o.uniform1i(c.loc("uLens"), R || y > 0 ? 1 : 0), o.uniform1i(c.loc("uSame"), n.same || l === a ? 1 : 0), o.uniform1i(c.loc("uRound"), n.round ? 1 : 0), o.uniform1f(c.loc("uFloor"), Math.min(Math.max(n.floor ?? (this.alpha ? 0 : 1), 0), 1)), o.uniform1f(c.loc("uAmplitude"), e.amplitude), o.uniform1f(c.loc("uLensWidth"), e.lensWidth), o.uniform1f(c.loc("uAberration"), e.aberration), o.uniform1f(c.loc("uBlur"), R ? Math.max(e.blur, G) : 0), o.uniform1f(c.loc("uBlurAhead"), e.blurAhead), o.uniform1f(c.loc("uBlurBehind"), e.blurBehind), o.uniform1f(c.loc("uNear"), G);
      let w = Math.min(e.palette.colors.length, 9);
      if (this.palKey !== e.palette) {
        this.palKey = e.palette;
        for (let p = 0; p < w; p++) this.pal.set(bt(e.palette.colors[p]), p * 3);
        this.ahead.set(bt(e.palette.ahead)), this.behind.set(bt(e.palette.behind));
      }
      if (o.uniform3fv(c.loc("uPal"), this.pal), o.uniform1i(c.loc("uPalCount"), Math.max(w, 1)), o.uniform3fv(c.loc("uAhead"), this.ahead), o.uniform3fv(c.loc("uBehind"), this.behind), o.uniform1f(c.loc("uLead"), e.lead), o.uniform1f(c.loc("uTail"), e.tail), o.uniform1f(c.loc("uStrength"), e.strength), o.uniform1f(c.loc("uRimWidth"), e.rimWidth), o.uniform1f(c.loc("uRimSoftness"), e.rimSoftness), o.uniform1f(c.loc("uCorner"), e.cornerRadius), o.uniform1f(c.loc("uUneven"), e.rimUnevenness), o.uniform1f(c.loc("uPulse"), e.rimPulse), o.uniform1f(c.loc("uHairW"), e.hairlineWidth), o.uniform1f(c.loc("uHairO"), e.hairlineOpacity), o.uniform1f(c.loc("uHairWhite"), e.hairlineWhite), o.uniform3fv(c.loc("uLumps"), r), this.quadDraw(c), s && s.count > 0) {
        let p = this.dot;
        o.enable(o.BLEND), o.blendFunc(o.ONE, o.ONE_MINUS_SRC_ALPHA), o.useProgram(p.p), o.uniform2f(p.loc("uSize"), this.sizePt.w, this.sizePt.h);
        let A = h / this.sizePt.w;
        o.uniform1f(p.loc("uScale"), A), o.uniform1f(p.loc("uPoint"), Math.ceil((e.particleSize + 1) * A) + 2), o.bindBuffer(o.ARRAY_BUFFER, this.dots), this.dotsSize < s.data.length && (o.bufferData(o.ARRAY_BUFFER, s.data.byteLength, o.DYNAMIC_DRAW), this.dotsSize = s.data.length), o.bufferSubData(o.ARRAY_BUFFER, 0, s.data, 0, s.count * 3), o.enableVertexAttribArray(0), o.vertexAttribPointer(0, 3, o.FLOAT, false, 0, 0), o.drawArrays(o.POINTS, 0, s.count), o.disable(o.BLEND);
      }
    }
    prime(t, e, r, s, n = {}) {
      if (!this.ok) return;
      let a = this.gl;
      a.enable(a.SCISSOR_TEST), a.scissor(0, 0, 1, 1), this.render(t, e, r, s, n), a.disable(a.SCISSOR_TEST), this.clear();
    }
    dispose() {
      if (!this.ok) return;
      let t = this.gl;
      this.dropScreen(this.screens.content), this.dropScreen(this.screens.revealed), this.screens = { content: null, revealed: null }, this.blank && t.deleteTexture(this.blank), this.blank = null;
      for (let e of this.scratches.values()) this.drop(e);
      this.scratches.clear();
      for (let e of [this.main, this.blur, this.copy, this.dot]) t.deleteProgram(e.p);
      t.deleteBuffer(this.quad), t.deleteBuffer(this.dots);
    }
  };
  function yi(element) { return getComputedStyle(element).backgroundColor; }
  var Ti = 393 * 852, Si = mt(0.22, 1, 0.36, 1), Jt = (i) => i, ki = 0.12, Mi = 150, Fi = 300, Ci = 9e6, Pi = 3e4, Li = 2e3, $i = "button, a[href], [role=button], input, select, textarea, summary, label, [data-wave-source]", te = (i, t, e) => Math.min(Math.max(i, t), e), ct = (i) => parseFloat(i) || 0, ee = (i) => {
    let t = window;
    typeof t.requestIdleCallback == "function" ? t.requestIdleCallback(i, { timeout: 600 }) : window.setTimeout(i, 1);
  }, ie = /* @__PURE__ */ new Map();
  function zi(i, t) {
    if (!i) return t;
    if (typeof i != "string") return i;
    if (i in Z) return Z[i];
    if (!/^#?[0-9a-f]{6}$/i.test(i)) return t;
    let e = i.replace("#", "").toLowerCase(), r = ie.get(e);
    return r || (r = Te(Se(e)), ie.set(e, r)), r;
  }
  function Di(i, t) {
    if (i === t) return true;
    if (!i || !t) return false;
    let e = Object.keys(i);
    if (e.length !== Object.keys(t).length) return false;
    let r = i, s = t;
    for (let n of e) if (r[n] !== s[n]) return false;
    return true;
  }
  var _i = ["content"], Bi = ["content", "revealed"], Rt = () => ({ canvas: null, ready: false, stale: true, busy: false, dirty: 0, cost: 0, last: 0, began: 0, broken: false, nodes: 0, size: 0, walk: 0, raster: 0, count: 0 });
  function At(i, t, e) {
    i.style.opacity = t >= 1 ? "" : String(Math.max(t, 0)), i.style.pointerEvents = e ? "" : "none", i.toggleAttribute("inert", !e), e ? i.removeAttribute("aria-hidden") : i.setAttribute("aria-hidden", "true");
  }
  var nt = class {
    constructor(t, e, r = null) {
      this.opts = {}, this.first = true, this.destroyed = false, this.canvas = null, this.renderer = null, this.failed = false, this.positioned = false, this.geom = null, this.geomDirty = true, this.epoch = 0, this.style = Ot("vertical"), this.styleDirty = true, this.total = it(this.style), this.particles = [], this.particlesKey = "", this.dots = { data: new Float32Array(0), count: 0 }, this.front = Et(), this.probe = Et(), this.spot = { x: 0, y: 0, a: 0 }, this.frame = { floor: 0, gain: 0, round: true, same: true }, this.patch = null, this.primed = false, this.slots = { content: Rt(), revealed: Rt() }, this.waiting = { content: false, revealed: false }, this.p = 0, this.run = null, this.runAt = 0, this.raf = 0, this.scrubbing = false, this.fading = false, this.mode = null, this.lensAt = null, this.lastProp = void 0, this.shown = NaN, this.srcEl = null, this.srcCss = { x: 0, y: 0, w: 1, h: 1 }, this.focusCss = null, this.src = { x: 0, y: 0, w: 1, h: 1 }, this.focus = null, this.held = false, this.playOpts = null, this.launchAt = 0, this.clearAt = 1, this.press = null, this.pointerInside = false, this.focusInside = false, this.refreshTimer = 0, this.releaseTimer = 0, this.abort = new AbortController(), this.still = null, this.lastGain = 0, this.lastFloor = 0, this.lastDraw = 0, this.tick = (s) => {
        this.raf = 0;
        let n = this.run;
        if (!n) {
          this.scrubbing && this.paint(s);
          return;
        }
        n.t0 < 0 && (n.t0 = s);
        let a = n.dur > 0 ? (s - n.t0) / n.dur : 1;
        if (a >= 1) {
          this.finish();
          return;
        }
        this.p = n.from + (n.to - n.from) * n.ease(a), this.paint(s), this.raf = requestAnimationFrame(this.tick);
      }, this.root = t, this.a = e, this.b = r, getComputedStyle(t).position === "static" && (t.style.position = "relative", this.positioned = true), this.still = typeof matchMedia == "function" ? matchMedia("(prefers-reduced-motion: reduce)") : null, this.observer = new MutationObserver((s) => this.onMutations(s)), this.observer.observe(t, { subtree: true, childList: true, attributes: true, characterData: true }), this.resizer = new ResizeObserver(() => this.onResize()), this.resizer.observe(t), this.listen();
    }
    update(t) {
      if (this.destroyed) return;
      let e = this.opts;
      this.opts = t;
      let r = this.first;
      this.first = false, (r || e.type !== t.type || e.palette !== t.palette || !Di(e.waveStyle, t.waveStyle)) && (this.styleDirty = true), (r || e.scale !== t.scale || e.resolution !== t.resolution || e.cornerRadius !== t.cornerRadius) && (this.geomDirty = true);
      let s = t.revealed, n = s !== void 0 && s !== this.lastProp;
      if (s !== void 0 && (this.lastProp = s), t.scrub != null) {
        this.scrubTo(t.scrub);
        return;
      }
      if (this.scrubbing) {
        this.scrubbing = false, this.go(s ?? this.p >= 0.5 ? 1 : 0);
        return;
      }
      if (r) {
        this.p = s ? 1 : 0, this.held = false, this.show(this.p), t.prewarm !== false && this.warm();
        return;
      }
      if (n) {
        this.go(s ? 1 : 0);
        return;
      }
      (this.styleDirty || this.geomDirty) && !this.run && this.p > 0 && this.p < 1 && this.invalidate();
    }
    setRevealedLayer(t) {
      var e;
      t !== this.b && (this.b = t, this.slots.revealed = Rt(), (e = this.renderer) == null || e.clearScreen("revealed"), this.shown = NaN, !this.run && !this.scrubbing && this.show(this.p >= 1 ? 1 : 0));
    }
    play(t) {
      this.destroyed || (this.halt(), this.scrubbing = false, this.p = 0, this.held = false, this.show(0), this.playOpts = t ?? null, this.go(1));
    }
    reverse() {
      this.destroyed || (this.scrubbing = false, this.go(0));
    }
    reset() {
      var t;
      this.destroyed || (this.halt(), this.scrubbing = false, this.p = 0, this.held = false, this.mode = null, (t = this.renderer) == null || t.clear(), this.canvas && (this.canvas.style.display = "none"), this.show(0), this.rest());
    }
    async prepare() {
      this.destroyed || this.opts.capture === false || this.motionless() || !this.ensureRenderer() || (this.flush(), await Promise.all(this.needed().map((t) => this.fresh(t) ? void 0 : this.capture(t))));
    }
    get debug() {
      let t = (e) => ({ ready: e.ready, stale: e.stale, busy: e.busy, cost: e.cost, walk: e.walk, raster: e.raster, nodes: e.nodes, size: e.size, count: e.count });
      return { progress: this.p, running: !!this.run, mode: this.fading ? "fade" : this.mode, gain: this.lastGain, floor: this.lastFloor, draw: this.lastDraw, clearAt: this.clearAt, duration: this.total, geometry: this.geom, source: this.src, webgl: !!this.renderer && !this.renderer.lost, content: t(this.slots.content), revealed: t(this.slots.revealed) };
    }
    destroy() {
      this.destroyed || (this.destroyed = true, this.halt(), clearTimeout(this.refreshTimer), clearTimeout(this.releaseTimer), this.abort.abort(), this.observer.disconnect(), this.resizer.disconnect(), this.dropRenderer(), this.positioned && (this.root.style.position = ""));
    }
    measure() {
      var t, e;
      this.geomDirty = false;
      let r = this.root, s = r.getBoundingClientRect(), n = getComputedStyle(r), a = r.offsetWidth, l = a > 0 && s.width > 0 ? s.width / a : 1;
      (!(l > 0) || Math.abs(l - 1) < 0.01) && (l = 1);
      let o = ct(n.borderLeftWidth), h = ct(n.borderTopWidth), u = ct(n.borderRightWidth), c = ct(n.borderBottomWidth), d = s.width / l, v = s.height / l, b = Math.max(d - o - u, 1), f = Math.max(v - h - c, 1), y = Math.min(d, v) / 2, g = (M, L) => {
        let B = M.split(" ")[0], E = parseFloat(B) || 0;
        return Math.max(Math.min(B.endsWith("%") ? E / 100 * d : E, y) - L, 0);
      }, R = g(n.borderTopLeftRadius, o), w = g(n.borderTopRightRadius, u), p = g(n.borderBottomRightRadius, u), A = g(n.borderBottomLeftRadius, o), C = this.opts.cornerRadius, $ = C != null && C >= 0 ? C : Math.max(R, w, p, A), F = C != null && C >= 0 && R + w + p + A === 0 ? `${C}px` : `${R}px ${w}px ${p}px ${A}px`, k = this.opts.scale ?? "auto", D = typeof k == "number" && k > 0 ? k : te(Math.sqrt(b * f / Ti), 0.6, 2.2), I = ((t = this.renderer) == null ? void 0 : t.maxTextureSize) || 4096, S = this.opts.resolution && this.opts.resolution > 0 ? this.opts.resolution : (window.devicePixelRatio || 1) * l, _ = Math.min(S, Math.sqrt(Ci / (b * f)), I / b, I / f), W = Math.max(1, Math.round(b * _)), U = Math.max(1, Math.round(f * _)), m = this.geom, x = !m || m.W !== W || m.H !== U || m.w !== b || m.h !== f || m.bl !== o || m.bt !== h, T = !m || m.k !== D || m.radius !== $;
      this.geom = { w: b, h: f, bw: d, bh: v, bl: o, bt: h, anc: l, k: D, vw: b / D, vh: f / D, bs: _, W, H: U, radius: $, radii: F };
      let P = this.canvas;
      if (P && ((P.width !== W || P.height !== U) && (P.width = W, P.height = U), P.style.borderRadius !== F && (P.style.borderRadius = F)), x && (this.epoch++, this.slots.content.stale = true, this.slots.revealed.stale = true), (x || T || this.styleDirty) && (this.restyle(), this.run || this.scrubbing)) {
        if ((e = this.srcEl) != null && e.isConnected) {
          let M = this.srcEl.getBoundingClientRect();
          M.width > 0 && M.height > 0 && (this.srcCss = this.local(M));
        }
        this.retime();
      }
    }
    local(t) {
      let e = this.geom, r = this.root.getBoundingClientRect();
      return { x: (t.left - r.left) / e.anc - e.bl, y: (t.top - r.top) / e.anc - e.bt, w: t.width / e.anc, h: t.height / e.anc };
    }
    restyle() {
      let t = this.geom;
      if (!t) return;
      this.styleDirty = false;
      let e = this.opts, r = Ot(e.type ?? "vertical"), s = e.waveStyle;
      if (s) {
        let l = r, o = s;
        for (let h in o) {
          let u = o[h];
          h !== "palette" && h !== "type" && h !== "cornerRadius" && typeof u == "number" && isFinite(u) && (l[h] = u);
        }
      }
      r.palette = zi(e.palette ?? s?.palette, r.palette), r.cornerRadius = t.radius / t.k;
      let n = Math.sqrt(t.k);
      r.hairlineWidth /= n, r.particleSize /= n, this.style = r, this.total = it(r);
      let a = `${Math.round(r.particleCount)}|${r.particleSize}|${r.particleLife}`;
      a !== this.particlesKey && (this.particlesKey = a, this.particles = Ue(r), this.dots.data.length < this.particles.length * 3 && (this.dots = { data: new Float32Array(this.particles.length * 3), count: 0 }));
    }
    aim(t) {
      var e, r;
      let s = this.opts, n = ((e = this.playOpts) == null ? void 0 : e.source) ?? s.source;
      if (t === 0 && this.held && n == null) return;
      let a = this.geom, l = performance.now(), o = this.press && l - this.press.t < Li ? this.press : null, h = null, u = null;
      if (n && typeof n.getBoundingClientRect == "function" ? h = n : n && "current" in n ? h = n.current : n && (u = n), !h && !u) {
        if ((r = o?.el) != null && r.isConnected) h = o.el;
        else if (!o) {
          let f = document.activeElement;
          f && f !== this.root && this.root.contains(f) && (h = f);
        }
      }
      if (h) {
        let f = h.getBoundingClientRect();
        f.width > 0 && f.height > 0 ? u = this.local(f) : h = null;
      }
      let c = s.type ?? "vertical", d = o ? this.local({ left: o.x, top: o.y, width: 0, height: 0 }) : null, v = null, b = this.playOpts && "focus" in this.playOpts ? this.playOpts.focus : s.focus;
      if (b !== void 0 ? v = b : d && (!h || h === o.el) && (v = { x: d.x, y: d.y }), !u) {
        let f = a.k;
        if (c === "center") {
          let y = d ?? { x: a.w / 2, y: a.h / 2 };
          u = { x: y.x - 29 * f, y: y.y - 29 * f, w: 58 * f, h: 58 * f };
        } else if (c === "horizontal") {
          let y = Math.min(a.h * 0.5, 240 * f);
          u = { x: -20 * f, y: (a.h - y) / 2, w: 40 * f, h: y };
        } else {
          let y = Math.min(a.w - 48 * f, 345 * f);
          u = { x: (a.w - y) / 2, y: a.h - 82 * f, w: y, h: 58 * f };
        }
      }
      this.srcEl = h, this.srcCss = u, this.focusCss = v;
    }
    retime() {
      let t = this.geom, e = this.style, r = t.k, s = this.srcCss;
      this.src = { x: s.x / r, y: s.y / r, w: s.w / r, h: s.h / r }, this.focus = this.focusCss ? { x: this.focusCss.x / r, y: this.focusCss.y / r } : null, this.total = it(e), this.launchAt = e.anticipation / this.total;
      let n = (o) => vt(o, this.src, t.vw, t.vh, e, this.focus, this.probe).hasCleared;
      if (!n(1)) {
        this.clearAt = 1;
        return;
      }
      let a = this.launchAt, l = 1;
      for (let o = 0; o < 22; o++) {
        let h = (a + l) / 2;
        n(h) ? l = h : a = h;
      }
      this.clearAt = l;
    }
    motionless() {
      var t;
      let e = this.opts.reducedMotion ?? "system";
      return e === "always" || e === "system" && !!((t = this.still) != null && t.matches);
    }
    needed() {
      return this.b ? Bi : _i;
    }
    fresh(t) {
      let e = this.slots[t];
      return e.ready && !e.stale;
    }
    halt() {
      cancelAnimationFrame(this.raf), this.raf = 0, this.run = null, this.fading = false, this.playOpts = this.playOpts && null;
    }
    go(t) {
      var e;
      if (this.destroyed) return;
      clearTimeout(this.refreshTimer), clearTimeout(this.releaseTimer), this.flush();
      let r = !this.run && (this.p <= 0 || this.p >= 1);
      if (r && this.p === t) {
        this.playOpts = null;
        return;
      }
      if (cancelAnimationFrame(this.raf), this.raf = 0, this.motionless() || !this.ensureRenderer()) {
        (e = this.renderer) == null || e.clear(), this.canvas && (this.canvas.style.display = "none"), this.fading = true, this.mode = null, this.run = { from: this.p, to: t, t0: -1, dur: Fi * Math.abs(t - this.p), ease: Jt }, this.raf = requestAnimationFrame(this.tick);
        return;
      }
      this.fading = false, this.measure(), (r || this.geomDirty) && (this.aim(t), this.mode = null), this.retime(), this.playOpts = null;
      let s = this.total;
      if (this.run = { from: this.p, to: t, t0: -1, dur: (t === 1 ? s : s / Math.max(this.style.returnSpeed, 0.05)) * 1e3, ease: t === 1 ? Jt : Si }, r) {
        let n = this.opts.capture !== false;
        this.runAt = performance.now();
        let a = n;
        for (let l of this.needed()) {
          let o = this.fresh(l);
          this.waiting[l] = n && !o, o || (a = false, n && !this.slots[l].busy && this.capture(l));
        }
        this.lensAt = a ? -1 / 0 : null;
      }
      this.canvas.style.display = "block", this.raf = requestAnimationFrame(this.tick);
    }
    paint(t) {
      if (this.fading || !this.renderer || this.renderer.lost) {
        this.show(this.p);
        return;
      }
      let e = performance.now();
      this.draw(t), this.lastDraw = performance.now() - e;
    }
    invalidate() {
      !this.raf && !this.destroyed && (this.raf = requestAnimationFrame(this.tick));
    }
    finish() {
      var t, e;
      let r = this.run.to;
      this.run = null, this.p = r, this.fading = false, this.mode = null, this.lensAt = null, this.waiting.content = this.waiting.revealed = false, this.lastGain = this.lastFloor = 0, this.held = r === 1, this.renderer && !this.renderer.lost && this.renderer.clear(), this.canvas && (this.canvas.style.display = "none"), this.show(r), this.rest(), (e = (t = this.opts).onFinish) == null || e.call(t, r === 1);
    }
    scrubTo(t) {
      let e = te(t, 0, 1);
      if (!this.scrubbing) {
        let r = !this.run && (this.p <= 0 || this.p >= 1);
        if (this.halt(), this.scrubbing = true, clearTimeout(this.refreshTimer), clearTimeout(this.releaseTimer), this.flush(), this.motionless() || !this.ensureRenderer()) this.fading = true;
        else {
          if (this.measure(), r && (this.aim(1), this.mode = null), this.retime(), this.waiting.content = this.waiting.revealed = false, this.lensAt = -1 / 0, this.opts.capture !== false) for (let s of this.needed()) !this.fresh(s) && !this.slots[s].busy && this.capture(s);
          this.canvas.style.display = "block";
        }
      }
      e === this.p && this.shown === this.shown && !this.styleDirty && !this.geomDirty || (this.p = e, this.invalidate());
    }
    draw(t) {
      let e = this.renderer;
      this.geomDirty ? this.measure() : this.styleDirty && (this.restyle(), this.retime());
      let r = this.geom, s = this.style, n = this.p;
      if (n <= 0 || n >= 1) {
        e.clear(), this.lastGain = this.lastFloor = 0, this.show(n >= 1 ? 1 : 0);
        return;
      }
      let a = !!this.b, l = vt(n, this.src, r.vw, r.vh, s, this.focus, this.front), o = this.slots.content, h = this.slots.revealed, u = this.opts.capture !== false, c = u && o.ready && !this.waiting.content && (!a || h.ready && !this.waiting.revealed), d = 0;
      c && (this.lensAt === null && (this.lensAt = t), d = this.scrubbing || this.lensAt === -1 / 0 ? 1 : z(0, Mi, t - this.lensAt));
      let v = 0, b = true, f = c, y = ki / this.total;
      a && (!this.scrubbing && this.mode === null && n > this.launchAt && n < this.clearAt + y && (this.mode = c ? "lens" : "plain"), !this.scrubbing && this.mode !== null && (f = this.mode === "lens"), f ? (b = false, n >= this.clearAt ? (this.show(1), v = 1 - z(this.clearAt, this.clearAt + y, n)) : this.show(0)) : (d = 0, this.show(l.hasCleared ? 1 : l.launched ? z(0.08, 0.7, l.moved) : 0))), this.lastGain = d, this.lastFloor = v, e.setSize(r.vw, r.vh), e.setBlur(s.blur);
      let g = Gt(n * this.total, r.vw, r.vh, s.cornerRadius, s.rimPulse), R = this.dots, w = 0;
      if (l.time > 0) {
        let A = this.src, C = this.particles, $ = this.spot;
        for (let F = 0; F < C.length; F++) {
          let k = C[F];
          Ie(k, l, A, s, $), !($.a <= 2e-3) && (R.data[w * 3] = $.x, R.data[w * 3 + 1] = $.y, R.data[w * 3 + 2] = Math.floor(k.size * 10) + Math.min($.a, 0.999), w++);
        }
      }
      R.count = w;
      let p = this.frame;
      p.floor = v, p.gain = d, p.same = b, c && this.patchLive(), e.render(l, s, g, R, p), u && this.chase(t, l, d > 0 && (l.energy > 0 || l.gravity > 0) || v > 0 || a && f && l.launched && n < this.clearAt + y);
    }
    patchLive() {
      let t = this.renderer, e = this.geom;
      if (!t || !e) return;
      let r = this.root.querySelectorAll("canvas[data-dw-live]");
      if (!r.length) return;
      let s = false, n = false;
      for (let a = 0; a < r.length; a++) {
        let l = r[a], o = this.a.contains(l) ? "content" : this.b && this.b.contains(l) ? "revealed" : null;
        if (!o || !l.width || !l.height) continue;
        let h = this.slots[o].canvas;
        if (!h || !t.has(o)) continue;
        let u = this.local(l.getBoundingClientRect()), c = e.bs, d = u.x * c, v = u.y * c, b = Math.max(0, Math.floor(d)), f = Math.max(0, Math.floor(v)), y = Math.min(h.width, Math.ceil(d + u.w * c)), g = Math.min(h.height, Math.ceil(v + u.h * c));
        if (y <= b || g <= f) continue;
        let R = y - b, w = g - f, p = this.patch;
        p || (p = this.patch = document.createElement("canvas")), (p.width !== R || p.height !== w) && (p.width = R, p.height = w);
        let A = p.getContext("2d");
        if (!A) return;
        A.setTransform(1, 0, 0, 1, 0, 0), A.globalCompositeOperation = "copy", A.drawImage(h, b, f, R, w, 0, 0, R, w), A.globalCompositeOperation = "source-over", A.drawImage(l, 0, 0, l.width, l.height, d - b, v - f, u.w * c, u.h * c), t.patchScreen(o, p, b, f), o === "content" ? s = true : n = true;
      }
      s && t.reblur("content"), n && t.reblur("revealed");
    }
    chase(t, e, r) {
      let s = this.opts.live ?? true, n = this.needed();
      for (let a = 0; a < n.length; a++) {
        let l = n[a], o = this.slots[l];
        if (!(o.busy || o.broken)) {
          if (this.waiting[l] || !o.ready) {
            this.capture(l);
            continue;
          }
          if (s === false || !r || this.scrubbing) {
            this.scrubbing && o.stale && this.capture(l);
            continue;
          }
          t - o.last < Math.max(90, o.cost * 6) || (!o.stale && s === "animations" && this.animating(l) && (o.stale = true), o.stale && this.capture(l));
        }
      }
    }
    animating(t) {
      let e = t === "content" ? this.a : this.b;
      return !e || typeof e.getAnimations != "function" ? false : e.getAnimations({ subtree: true }).some((r) => r.playState === "running");
    }
    show(t) {
      if (t === this.shown) return;
      this.shown = t;
      let e = this.b;
      if (!e) At(this.a, 1, true);
      else {
        let r = t > 0.5;
        At(this.a, t >= 1 ? 0 : 1, !r), At(e, t, r);
      }
      this.flush();
    }
    ensureRenderer() {
      if (this.renderer) return this.renderer.lost ? null : this.renderer;
      if (this.failed || this.destroyed) return null;
      let t = document.createElement("canvas");
      t.setAttribute("data-dw-skip", ""), t.setAttribute("aria-hidden", "true");
      let e = t.style;
      e.position = "absolute", e.left = e.top = "0", e.width = e.height = "100%", e.pointerEvents = "none", e.zIndex = "1", e.display = "none";
      let r = new dt(t, { alpha: true });
      if (!r.ok) return this.failed = true, null;
      let s = { signal: this.abort.signal };
      return t.addEventListener("webglcontextlost", (n) => {
        n.preventDefault(), this.slots.content.ready = this.slots.revealed.ready = false, this.run && this.finish();
      }, s), t.addEventListener("webglcontextrestored", () => {
        this.destroyed || this.canvas !== t || (this.renderer = new dt(t, { alpha: true }), this.primed = false, this.slots.content.stale = this.slots.revealed.stale = true, this.scheduleRefresh(true));
      }, s), this.root.appendChild(t), this.canvas = t, this.renderer = r, this.primed = false, this.slots.content.ready = this.slots.revealed.ready = false, this.geomDirty = true, this.flush(), r;
    }
    dropRenderer() {
      var t, e;
      let r = this.renderer, s = this.canvas;
      this.renderer = null, this.canvas = null;
      for (let n of ["content", "revealed"]) {
        let a = this.slots[n];
        a.ready = false, a.stale = true, a.canvas = null;
      }
      r != null && r.ok && (r.dispose(), (e = (t = s?.getContext("webgl2")) == null ? void 0 : t.getExtension("WEBGL_lose_context")) == null || e.loseContext()), s?.remove(), this.destroyed || this.flush();
    }
    async capture(t) {
      let e = this.slots[t], r = t === "content" ? this.a : this.b, s = this.renderer;
      if (e.busy || this.destroyed || !r || !s || s.lost) return;
      this.flush(), (this.geomDirty || !this.geom) && this.measure();
      let n = this.geom, a = this.root, l = this.canvas, o = t === "content" ? this.b : this.a, h = e.dirty, u = this.epoch, c = performance.now();
      e.busy = true, e.began = c;
      let d = false;
      try {
        let v = (g) => g === l || g === o || g.hasAttribute("data-dw-skip") || g.hasAttribute("data-dw-live"), b = yi(a), f, y = this.opts.capture;
        if (typeof y == "function") f = await y({ element: a, slot: t, width: n.w, height: n.h, scale: n.bs, background: b, ignore: v });
        else throw new Error("A canvas capture callback is required");
        if (this.destroyed || this.renderer !== s || s.lost || u !== this.epoch) return;
        s.setScreen(f, n.vw, n.vh, this.style.blur, t), e.ready = true, e.stale = e.dirty !== h, e.broken = false, e.count++, d = true;
      } catch (v) {
        e.broken = true, typeof console < "u" && console.warn("distortion-waves: could not picture the element; the wave runs without its lens.", v);
      } finally {
        e.busy = false, e.last = performance.now(), e.cost = e.last - c;
      }
      this.destroyed || (d && (c >= this.runAt || !e.stale) && (this.waiting[t] = false), e.broken && (this.waiting[t] = false), this.scrubbing ? this.invalidate() : this.run || (d && this.prime(), this.scheduleRefresh()));
    }
    prime() {
      let t = this.renderer, e = this.geom;
      if (this.primed || !t || t.lost || !e) return;
      let r = this.needed();
      for (let h = 0; h < r.length; h++) if (!this.slots[r[h]].ready) return;
      this.primed = true;
      let s = this.style, n = Math.min(e.vw, e.vh) / 4, a = { x: (e.vw - n) / 2, y: (e.vh - n) / 2, w: n, h: n }, l = vt((s.anticipation + s.travel * 0.1) / it(s), a, e.vw, e.vh, s, null, this.probe), o = this.dots.data.length >= 3 ? this.dots : null;
      o && (o.data[0] = e.vw / 2, o.data[1] = e.vh / 2, o.data[2] = 10.5, o.count = 1), t.setSize(e.vw, e.vh), t.setBlur(s.blur), t.prime(l, s, Gt(0, e.vw, e.vh, s.cornerRadius, s.rimPulse), o, { floor: 0, gain: 1, round: true, same: !this.b }), o && (o.count = 0);
    }
    warm() {
      this.opts.capture !== false && ee(() => {
        this.destroyed || this.run || this.scrubbing || this.motionless() || !this.ensureRenderer() || (this.refresh(), this.rest());
      });
    }
    refresh() {
      if (!(this.destroyed || this.run || this.scrubbing || this.opts.capture === false || !this.renderer || this.renderer.lost)) {
        this.flush();
        for (let t of this.needed()) {
          let e = this.slots[t];
          !this.fresh(t) && !e.busy && !e.broken && this.capture(t);
        }
      }
    }
    scheduleRefresh(t = false) {
      if (this.destroyed || this.run || this.scrubbing || this.opts.capture === false || !this.renderer || this.renderer.lost || !t && !this.pointerInside && !this.focusInside || this.fresh("content") && (!this.b || this.fresh("revealed"))) return;
      clearTimeout(this.refreshTimer);
      let e = Math.max(this.slots.content.cost, this.slots.revealed.cost);
      this.refreshTimer = window.setTimeout(() => ee(() => this.refresh()), Math.max(140, e * 8));
    }
    rest() {
      this.destroyed || (this.scheduleRefresh(), clearTimeout(this.releaseTimer), !(this.pointerInside || this.focusInside || !this.renderer) && (this.releaseTimer = window.setTimeout(() => {
        this.destroyed || this.run || this.scrubbing || this.pointerInside || this.focusInside || this.dropRenderer();
      }, Pi)));
    }
    mark(t) {
      if (t && t !== this.root) {
        let n = t.nodeType === 1 ? t : t.parentElement, a = n && typeof n.closest == "function" ? n.closest("[data-dw-skip],canvas[data-dw-live]") : null;
        if (a && this.root.contains(a)) return false;
      }
      let e = this.slots.content, r = this.slots.revealed, s = !!t && this.a.contains(t);
      return !s && t && this.b && this.b.contains(t) || (e.dirty++, e.stale = true, e.broken = false), s || (r.dirty++, r.stale = true, r.broken = false), true;
    }
    onMutations(t) {
      let e = false;
      for (let r of t) {
        let s = r.target;
        if (s !== this.canvas) {
          if (r.type === "attributes") {
            if ((s === this.a || s === this.b) && (r.attributeName === "style" || r.attributeName === "inert" || r.attributeName === "aria-hidden")) continue;
          } else if (r.type === "childList" && s === this.root) {
            let n = true;
            for (let a of [r.addedNodes, r.removedNodes]) for (let l = 0; l < a.length; l++) {
              let o = a[l];
              o.nodeType === 1 && o.hasAttribute("data-dw-skip") || (n = false);
            }
            if (n) continue;
          }
          this.mark(s) && (e = true);
        }
      }
      e && this.scheduleRefresh();
    }
    flush() {
      let t = this.observer.takeRecords();
      t.length && this.onMutations(t);
    }
    onResize() {
      let t = this.geom;
      this.geomDirty = true, t && (this.scrubbing ? this.invalidate() : this.run || this.scheduleRefresh(true));
    }
    listen() {
      var t;
      let e = this.root, r = { signal: this.abort.signal, passive: true }, s = { ...r, capture: true }, n = (l) => {
        this.mark(l.target) && this.scheduleRefresh();
      };
      e.addEventListener("pointerdown", (l) => {
        let o = l.target, h = o && typeof o.closest == "function" ? o.closest($i) : null;
        this.press = { el: h && e.contains(h) ? h : null, x: l.clientX, y: l.clientY, t: performance.now() };
      }, s), e.addEventListener("pointerenter", () => {
        this.pointerInside = true, clearTimeout(this.releaseTimer), !this.renderer && !this.run && this.opts.capture !== false ? this.warm() : this.scheduleRefresh();
      }, r), e.addEventListener("pointerleave", () => {
        this.pointerInside = false, !this.run && !this.scrubbing && this.rest();
      }, r), e.addEventListener("pointerover", n, r), e.addEventListener("pointerout", n, r), e.addEventListener("focusin", (l) => {
        this.focusInside = true, clearTimeout(this.releaseTimer), n(l);
      }, r), e.addEventListener("focusout", (l) => {
        let o = l.relatedTarget;
        this.focusInside = !!o && e.contains(o), n(l), !this.focusInside && !this.run && !this.scrubbing && this.rest();
      }, r);
      for (let l of ["input", "change", "transitionend", "animationend"]) e.addEventListener(l, n, r);
      e.addEventListener("scroll", n, s), e.addEventListener("load", (l) => {
        this.mark(l.target), this.scheduleRefresh(true);
      }, s);
      let a = document.fonts;
      (t = a?.addEventListener) == null || t.call(a, "loadingdone", () => {
        this.mark(null), this.scheduleRefresh(true);
      }, r);
    }
  };
  return Ee(Wi);
})();
export const WaveController = DW.WaveController;
