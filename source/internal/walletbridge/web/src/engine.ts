// Entry of the background engine page (DA-54): /engine loads /railgun.js, then this.
(globalThis as unknown as { AccessLayerRailgun?: { engineMain(): Promise<void> } }).AccessLayerRailgun?.engineMain();
