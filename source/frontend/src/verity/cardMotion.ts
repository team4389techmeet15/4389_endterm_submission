export interface CardSpring {
  angle: number;
  velocity: number;
}

// Advances the reference's damped flip spring with bounded substeps across display refresh rates.
export function stepCardSpring(state: CardSpring, target: number, elapsed: number): CardSpring {
  const stiffness = 60 * 0.3136;
  const damping = 2 * Math.sqrt(stiffness) * 0.78;
  const duration = Math.max(0, Math.min(0.05, elapsed));
  const steps = Math.max(1, Math.ceil(duration * 120));
  const dt = duration / steps;
  let { angle, velocity } = state;
  for (let i = 0; i < steps; i++) {
    velocity += (stiffness * (target - angle) - damping * velocity) * dt;
    angle += velocity * dt;
  }
  return { angle, velocity };
}
