// Minimal declarations for the untyped modules the Railgun bundle uses (DA-52).
declare module "snarkjs" {
  export const groth16: {
    fullProve(...args: unknown[]): Promise<unknown>;
    verify(...args: unknown[]): Promise<boolean>;
  };
}

declare module "level-js" {
  export default class LevelJS {
    constructor(location: string);
  }
}
