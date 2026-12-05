import { test } from "node:test";
import assert from "node:assert/strict";
import { build } from "esbuild";
const bundled = await build({ entryPoints: ["src/verity/contactActivity.ts"], bundle: true, platform: "node", format: "esm", write: false });
const { activityAmount, contactActivity, contactTotal } = await import(`data:text/javascript;base64,${Buffer.from(bundled.outputFiles[0].text).toString("base64")}`);
const contact = { id: "contact-a", label: "Alice", address: "0x373b00000000000000000000000000000000dd9a", source: "settings" };
const row = { id: 1, chainId: 11155111, block: 10, txHash: `0x${"ab".repeat(32)}`, logIndex: -1, kind: "tx_sent", counterparty: contact.address, label: "Alice", token: "", symbol: "ETH", decimals: 18, amount: "10000000000000001", ok: true, flag: "", createdMs: 1000 };
test("activity preserves wei precision and rejects malformed units", () => {
 assert.equal(activityAmount("10000000000000001",18),"0.010000000000000001");
 assert.equal(activityAmount("43000000",6),"43");
 assert.equal(activityAmount("1000",0),"1000");
 assert.equal(activityAmount("-1",18),null);
 assert.equal(activityAmount("1",37),null);
});
test("watch and payment history are combined without double-counting a known transfer", () => {
 const memory = { recentPayments: [{to:contact.address,asset:"ETH",amount:"0.010000000000000001",date:"2026-12-02",state:"confirmed",txHash:row.txHash}, {to:contact.address,asset:"USDC",amount:"3.75",date:"2026-12-01",state:"confirmed"}] };
 const result=contactActivity(contact,[row],memory);
 assert.equal(result.length,2);
 assert.equal(contactTotal(result,false),"3.75 USDC, 0.010000000000000001 ETH");
});
test("failed and flagged observations never inflate totals; incoming rows count separately", () => {
 const result=contactActivity(contact,[row,{...row,id:2,kind:"tx_received",amount:"20000000000000000"},{...row,id:3,ok:false,amount:"90000000000000000"},{...row,id:4,flag:"fake_token",amount:"99999999999999999"}],null);
 assert.equal(contactTotal(result,false),"0.010000000000000001 ETH");
 assert.equal(contactTotal(result,true),"0.02 ETH");
});

test("legacy native rows recover ETH identity and deduplicate decimal-equivalent history", () => {
 const memory={recentPayments:[{to:contact.address,asset:"ETH",amount:"0.010000",date:"2026-12-02",state:"confirmed",txHash:row.txHash}]};
 const result=contactActivity(contact,[{...row,symbol:"",decimals:0,amount:"10000000000000000"}],memory,11155111);
 assert.equal(result.length,1);
 assert.equal(result[0].asset,"ETH");
 assert.equal(result[0].amount,"0.01");
 assert.equal(contactTotal(result,false),"0.01 ETH");
 const unknown=contactActivity(contact,[{...row,kind:"token_sent",symbol:"",token:"0x1234",decimals:6,amount:"10000"}],null);
 assert.equal(unknown[0].asset,"Unknown token");
 assert.equal(unknown[0].priceAsset,undefined);
});

test("USD values use exact oracle decimals and reject unsupported, failed or cross-chain rows", async () => {
 const {contactUSD}=await import(`data:text/javascript;base64,${Buffer.from(bundled.outputFiles[0].text).toString("base64")}`);
 const quote={chainId:11155111,asset:"ETH",priceUSD:"2345.67891234",updatedAtMs:1000,block:10,feed:"0xfeed"};
 const valued=contactActivity(contact,[row],null)[0];
 assert.equal(contactUSD(valued,quote),"$23.46");
 assert.equal(contactUSD({...valued,amount:"0.000000000000000001"},quote),"< $0.01");
 assert.equal(contactUSD({...valued,amount:"100000000000000000000.1"},{...quote,priceUSD:"1"}),"$100,000,000,000,000,000,000.10");
 assert.equal(contactUSD(valued,{...quote,chainId:31337}),null);
 assert.equal(contactUSD({...valued,state:"Failed"},quote),null);
 assert.equal(contactUSD({...valued,priceAsset:undefined},quote),null);
 assert.equal(contactUSD(valued,null),null);
 assert.equal(contactUSD(valued,{...quote,priceUSD:"0"}),null);
});

test("native ETH system logs replace their transaction envelope without hiding repeated internal transfers", () => {
 const system={...row,id:2,kind:"token_sent",logIndex:0,token:"0xfffffffffffffffffffffffffffffffffffffffe",symbol:"",amount:"10000000000000000"};
 const envelope={...row,amount:system.amount};
 const memory={recentPayments:[{to:contact.address,asset:"ETH",amount:"0.01",date:"2026-12-02",state:"confirmed",txHash:row.txHash}]};
 const result=contactActivity(contact,[envelope,system],memory,11155111);
 assert.equal(result.length,1);
 assert.equal(result[0].asset,"ETH");
 assert.equal(contactTotal(result,false),"0.01 ETH");
 const repeated=contactActivity(contact,[envelope,system,{...system,id:3,logIndex:1}],memory,11155111);
 assert.equal(repeated.length,2);
 assert.equal(contactTotal(repeated,false),"0.02 ETH");
});
