package vehicle

import (
	"time"

	"github.com/karlo/fms-backend/internal/platform/conv"
	"github.com/karlo/fms-backend/internal/store"
)

// DTO is the JSON representation of a vehicle, including a few joined labels.
type DTO struct {
	// Owning account — populated only in the platform-admin cross-account list.
	TenantID   *int64  `json:"tenant_id,omitempty" validate:"optional"`
	TenantName *string `json:"tenant_name,omitempty" validate:"optional"`
	ID         int64   `json:"id"`
	// MasterDataID pairs the row with karlo_masterdata (the id TMS uses).
	// Null until vehiclesync or write-through has paired it.
	MasterDataID   *string  `json:"master_data_id" extensions:"x-nullable"`
	LicensePlate   string   `json:"license_plate"`
	Manufacturer   *string  `json:"manufacturer" extensions:"x-nullable"`
	VehicleType    *string  `json:"vehicle_type" extensions:"x-nullable"`
	BoxType        *string  `json:"box_type" extensions:"x-nullable"`
	UnitYear       *int32   `json:"unit_year" extensions:"x-nullable"`
	HullNo         *string  `json:"hull_no" extensions:"x-nullable"`
	Color          *string  `json:"color" extensions:"x-nullable"`
	FleetGroupID   *int64   `json:"fleet_group_id" extensions:"x-nullable"`
	FleetGroupName *string  `json:"fleet_group_name" extensions:"x-nullable"`
	Status         string   `json:"status"`
	Garage         *string  `json:"garage" extensions:"x-nullable"`
	Odometer       *float64 `json:"odometer" extensions:"x-nullable"`
	Hourmeter      *float64 `json:"hourmeter" extensions:"x-nullable"`
	FuelTankLiters *float64 `json:"fuel_tank_liters" extensions:"x-nullable"`
	FuelRatioKmpl  *float64 `json:"fuel_ratio_kmpl" extensions:"x-nullable"`
	// Toll class and lorry dimensions.
	//
	// Axles decides the toll class — 2 is Golongan II, 3 is III, 4 is IV, 5 or
	// more is V — and nil means UNKNOWN, never a default. A guessed class
	// misprices every truck that has a real axle count, and does it invisibly
	// because the figure looks precise.
	//
	// GolonganOverride exists because two axles is ambiguous: BPJT splits
	// two-axle vehicles between Golongan I ("pick up / truk kecil") and
	// Golongan II on size, which an axle count cannot decide.
	//
	// The dimensions let routing apply the height, width and weight limits it
	// already reads from OpenStreetMap; without them every route uses
	// fleet-wide defaults.
	Axles            *int16     `json:"axles" extensions:"x-nullable"`
	GolonganOverride *int16     `json:"golongan_override" extensions:"x-nullable"`
	LengthM          *float64   `json:"length_m" extensions:"x-nullable"`
	WidthM           *float64   `json:"width_m" extensions:"x-nullable"`
	HeightM          *float64   `json:"height_m" extensions:"x-nullable"`
	MaxWeightKg      *float64   `json:"max_weight_kg" extensions:"x-nullable"`
	TrackerID        *int64     `json:"tracker_id" extensions:"x-nullable"`
	TrackerImei      *string    `json:"tracker_imei" extensions:"x-nullable"`
	TrackerPhone     *string    `json:"tracker_phone" extensions:"x-nullable"`
	CurrentDriverID  *int64     `json:"current_driver_id" extensions:"x-nullable"`
	DriverName       *string    `json:"driver_name" extensions:"x-nullable"`
	DriverPhone      *string    `json:"driver_phone" extensions:"x-nullable"`
	Notes            *string    `json:"notes" extensions:"x-nullable"`
	CreatedAt        *time.Time `json:"created_at" extensions:"x-nullable"`
	UpdatedAt        *time.Time `json:"updated_at" extensions:"x-nullable"`
}

// CreateRequest is the create-vehicle body.
type CreateRequest struct {
	LicensePlate     string   `json:"license_plate"`
	Manufacturer     *string  `json:"manufacturer" validate:"optional" extensions:"x-nullable"`
	VehicleType      *string  `json:"vehicle_type" validate:"optional" extensions:"x-nullable"`
	BoxType          *string  `json:"box_type" validate:"optional" extensions:"x-nullable"`
	UnitYear         *int32   `json:"unit_year" validate:"optional" extensions:"x-nullable"`
	HullNo           *string  `json:"hull_no" validate:"optional" extensions:"x-nullable"`
	FleetGroupID     *int64   `json:"fleet_group_id" validate:"optional" extensions:"x-nullable"`
	Status           *string  `json:"status" validate:"optional" extensions:"x-nullable"`
	Garage           *string  `json:"garage" validate:"optional" extensions:"x-nullable"`
	Odometer         *float64 `json:"odometer" validate:"optional" extensions:"x-nullable"`
	Hourmeter        *float64 `json:"hourmeter" validate:"optional" extensions:"x-nullable"`
	FuelTankLiters   *float64 `json:"fuel_tank_liters" validate:"optional" extensions:"x-nullable"`
	FuelRatioKmpl    *float64 `json:"fuel_ratio_kmpl" validate:"optional" extensions:"x-nullable"`
	Axles            *int16   `json:"axles" validate:"optional" extensions:"x-nullable"`
	GolonganOverride *int16   `json:"golongan_override" validate:"optional" extensions:"x-nullable"`
	LengthM          *float64 `json:"length_m" validate:"optional" extensions:"x-nullable"`
	WidthM           *float64 `json:"width_m" validate:"optional" extensions:"x-nullable"`
	HeightM          *float64 `json:"height_m" validate:"optional" extensions:"x-nullable"`
	MaxWeightKg      *float64 `json:"max_weight_kg" validate:"optional" extensions:"x-nullable"`
	TrackerID        *int64   `json:"tracker_id" validate:"optional" extensions:"x-nullable"`
	CurrentDriverID  *int64   `json:"current_driver_id" validate:"optional" extensions:"x-nullable"`
	Notes            *string  `json:"notes" validate:"optional" extensions:"x-nullable"`
}

// UpdateRequest is the update-vehicle body (all fields optional/patch-style).
type UpdateRequest struct {
	LicensePlate     *string  `json:"license_plate" validate:"optional" extensions:"x-nullable"`
	Manufacturer     *string  `json:"manufacturer" validate:"optional" extensions:"x-nullable"`
	VehicleType      *string  `json:"vehicle_type" validate:"optional" extensions:"x-nullable"`
	BoxType          *string  `json:"box_type" validate:"optional" extensions:"x-nullable"`
	UnitYear         *int32   `json:"unit_year" validate:"optional" extensions:"x-nullable"`
	HullNo           *string  `json:"hull_no" validate:"optional" extensions:"x-nullable"`
	FleetGroupID     *int64   `json:"fleet_group_id" validate:"optional" extensions:"x-nullable"`
	Status           *string  `json:"status" validate:"optional" extensions:"x-nullable"`
	Garage           *string  `json:"garage" validate:"optional" extensions:"x-nullable"`
	Odometer         *float64 `json:"odometer" validate:"optional" extensions:"x-nullable"`
	Hourmeter        *float64 `json:"hourmeter" validate:"optional" extensions:"x-nullable"`
	FuelTankLiters   *float64 `json:"fuel_tank_liters" validate:"optional" extensions:"x-nullable"`
	FuelRatioKmpl    *float64 `json:"fuel_ratio_kmpl" validate:"optional" extensions:"x-nullable"`
	Axles            *int16   `json:"axles" validate:"optional" extensions:"x-nullable"`
	GolonganOverride *int16   `json:"golongan_override" validate:"optional" extensions:"x-nullable"`
	LengthM          *float64 `json:"length_m" validate:"optional" extensions:"x-nullable"`
	WidthM           *float64 `json:"width_m" validate:"optional" extensions:"x-nullable"`
	HeightM          *float64 `json:"height_m" validate:"optional" extensions:"x-nullable"`
	MaxWeightKg      *float64 `json:"max_weight_kg" validate:"optional" extensions:"x-nullable"`
	Notes            *string  `json:"notes" validate:"optional" extensions:"x-nullable"`
}

// AssignTrackerRequest binds a tracker to a vehicle (null unbinds).
type AssignTrackerRequest struct {
	TrackerID *int64 `json:"tracker_id" validate:"optional" extensions:"x-nullable"`
}

// AssignDriverRequest sets a vehicle's current driver (null clears).
type AssignDriverRequest struct {
	DriverID *int64 `json:"driver_id" validate:"optional" extensions:"x-nullable"`
}

func fromVehicle(v store.Vehicle) DTO {
	return DTO{
		ID: v.ID, MasterDataID: v.MasterDataID, LicensePlate: v.LicensePlate, Manufacturer: v.Manufacturer,
		VehicleType: v.VehicleType, BoxType: v.BoxType, UnitYear: v.UnitYear, HullNo: v.HullNo, Color: v.Color,
		FleetGroupID: v.FleetGroupID, Status: v.Status, Garage: v.Garage,
		Odometer: conv.NumF(v.Odometer), Hourmeter: conv.NumF(v.Hourmeter),
		FuelTankLiters: v.FuelTankLiters, FuelRatioKmpl: v.FuelRatioKmpl,
		Axles: v.Axles, GolonganOverride: v.GolonganOverride,
		LengthM: v.LengthM, WidthM: v.WidthM, HeightM: v.HeightM,
		MaxWeightKg: v.MaxWeightKg,
		TrackerID:   v.TrackerID, CurrentDriverID: v.CurrentDriverID, Notes: v.Notes,
		CreatedAt: conv.Time(v.CreatedAt), UpdatedAt: conv.Time(v.UpdatedAt),
	}
}

func fromGetRow(v store.GetVehicleRow) DTO {
	return DTO{
		ID: v.ID, MasterDataID: v.MasterDataID, LicensePlate: v.LicensePlate, Manufacturer: v.Manufacturer,
		VehicleType: v.VehicleType, BoxType: v.BoxType, UnitYear: v.UnitYear, HullNo: v.HullNo, Color: v.Color,
		FleetGroupID: v.FleetGroupID, FleetGroupName: v.FleetGroupName, Status: v.Status, Garage: v.Garage,
		Odometer: conv.NumF(v.Odometer), Hourmeter: conv.NumF(v.Hourmeter),
		FuelTankLiters: v.FuelTankLiters, FuelRatioKmpl: v.FuelRatioKmpl,
		Axles: v.Axles, GolonganOverride: v.GolonganOverride,
		LengthM: v.LengthM, WidthM: v.WidthM, HeightM: v.HeightM,
		MaxWeightKg: v.MaxWeightKg,
		TrackerID:   v.TrackerID, TrackerImei: v.TrackerImei, TrackerPhone: v.TrackerPhone,
		CurrentDriverID: v.CurrentDriverID, DriverName: v.DriverName, DriverPhone: v.DriverPhone,
		Notes: v.Notes, CreatedAt: conv.Time(v.CreatedAt), UpdatedAt: conv.Time(v.UpdatedAt),
	}
}

func fromListRow(v store.ListVehiclesRow) DTO {
	return DTO{
		ID: v.ID, MasterDataID: v.MasterDataID, LicensePlate: v.LicensePlate, Manufacturer: v.Manufacturer,
		VehicleType: v.VehicleType, BoxType: v.BoxType, UnitYear: v.UnitYear, HullNo: v.HullNo, Color: v.Color,
		FleetGroupID: v.FleetGroupID, FleetGroupName: v.FleetGroupName, Status: v.Status, Garage: v.Garage,
		Odometer: conv.NumF(v.Odometer), Hourmeter: conv.NumF(v.Hourmeter),
		FuelTankLiters: v.FuelTankLiters, FuelRatioKmpl: v.FuelRatioKmpl,
		Axles: v.Axles, GolonganOverride: v.GolonganOverride,
		LengthM: v.LengthM, WidthM: v.WidthM, HeightM: v.HeightM,
		MaxWeightKg: v.MaxWeightKg,
		TrackerID:   v.TrackerID, TrackerImei: v.TrackerImei,
		CurrentDriverID: v.CurrentDriverID, DriverName: v.DriverName, Notes: v.Notes,
		CreatedAt: conv.Time(v.CreatedAt), UpdatedAt: conv.Time(v.UpdatedAt),
	}
}
