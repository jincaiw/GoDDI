import { get,post } from './client';

export interface InventoryOption {
  id:string;kind:'site'|'space'|'link'|'vlan';name:string;site_id?:string;space_id?:string;
}
export interface Observation {
  id:string; source:string; at:number; name:string; mac:string; action?:string;
  asset_id?:string;asset_name?:string;asset_mac?:string; site?:string;reference?:string;recent:boolean;
}
export type ReviewAction = 'ignore'|'handoff'|'confirm';
export interface Decision {
  id:number;action:ReviewAction;owner:string;until_ms:number;note:string;created_at:number;actor:string;current:boolean;
}
export interface InventoryRow {
  space_id:string;space:string;site:string;vlan:number;vlan_name:string;cidr:string;ip_address:string;address_id?:string;
  planned:string;mac:string;name:string;owner:string;dhcp?:Observation;sources:Observation[];truncated?:boolean;
  state:'conflict'|'unplanned'|'unknown'|'observed'|'consistent';evidence:string;review?:Decision;
}
export interface InventoryPage {
  rows:InventoryRow[];next?:string;as_of:number;window_hours:number;
}
export const inventoryOptions=()=>get<InventoryOption[]>('/ipam/inventory-options');
export const fetchInventory=(space_id:string,after:string,ip_address:string)=>get<InventoryPage>('/ddi/inventory',{space_id,after,ip_address});
export const reviewInventory=(row:InventoryRow,action:ReviewAction,owner:string,note:string,until_ms:number)=>post<Decision>('/ddi/inventory/reviews',{
  space_id:row.space_id,ip_address:row.ip_address,evidence:row.evidence,previous:row.review?.id??0,action,owner,note,until_ms
});
