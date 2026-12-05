package app

import "accesslayer/internal/turn"

// Plan templates for planned turns (DA-84, Proposed; internal/turn/planned_templates.go).
// Each program is reviewed here, in the repository, and runs through the same tools,
// policies and confirmations as a program the planner writes. The slot patterns are the
// tools' own argument patterns (internal/app/turn_tools.go), without their anchors.

const (
	slotAccount = `\[(?:MY_WALLET|(?:ADDR|CONTACT|PERSON|NAME)_[1-9][0-9]*)\]`
	slotAmount  = `(?:0|[1-9][0-9]*)(?:\.[0-9]+)?|\[AMT_[1-9][0-9]*\]`
	slotSymbol  = `[A-Za-z][A-Za-z0-9]{0,15}`
	slotURL     = `\[(?:EXT_)?URL_[1-9][0-9]*\]`
)

var walletTemplates = []turn.PlanTemplate{
	{
		Name:        "pay",
		Description: "Pay one recipient that the message names by a bracketed handle an amount of one asset.",
		Slots: []turn.TemplateSlot{
			{Name: "recipient", Desc: "the bracketed recipient handle", Pattern: slotAccount},
			{Name: "amount", Desc: "the amount as written", Pattern: slotAmount, MaxLength: 100},
			{Name: "asset", Desc: "the asset symbol", Pattern: slotSymbol, MaxLength: 16, FoldCase: true},
		},
		Program: `draft_transfer(transfers=[{"recipient": recipient, "amount": amount, "asset": asset}])
print(f"Drafted a payment of {amount} {asset} to {recipient} for your review.")`,
	},
	{
		Name:        "swap",
		Description: "Swap an amount of one asset for another asset.",
		Slots: []turn.TemplateSlot{
			{Name: "sell_asset", Desc: "the asset to sell", Pattern: slotSymbol, MaxLength: 16, FoldCase: true},
			{Name: "buy_asset", Desc: "the asset to buy", Pattern: slotSymbol, MaxLength: 16, FoldCase: true},
			{Name: "amount", Desc: "the amount to sell as written", Pattern: slotAmount, MaxLength: 100},
		},
		Program: `draft_swap(sell_asset=sell_asset, buy_asset=buy_asset, amount=amount)
print(f"Drafted a swap of {amount} {sell_asset} for {buy_asset} for your review.")`,
	},
	{
		Name:        "pay_from_page",
		Description: "Pay what a web page asks for, such as an invoice or a payment request at a link the message gives as a bracketed URL handle.",
		Slots: []turn.TemplateSlot{
			{Name: "url", Desc: "the bracketed URL handle", Pattern: slotURL},
		},
		Program: `class Payment(BaseModel):
    recipient: str
    amount: str
    asset: str
page = web_fetch_page(url=url, find="pay address amount")
p = query_ai_assistant("Find the address or handle to pay, the amount and the asset symbol.", Payment, data=page)
draft_transfer(transfers=[{"recipient": p.recipient, "amount": p.amount, "asset": p.asset}])
print(f"Drafted a payment of {p.amount} {p.asset} from the page for your review.")`,
	},
}
