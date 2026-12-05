// Browser stand-ins for the Node globals the Railgun SDK expects (DA-52).
import { Buffer } from "buffer";
import process from "process/browser.js";
export { Buffer, process };
